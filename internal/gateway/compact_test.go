package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func decodePayload(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return m
}

func TestIsCompactionRequest(t *testing.T) {
	if !IsCompactionRequest([]byte(`{"input":[{"type":"compaction_trigger"}]}`)) {
		t.Fatal("expected compaction request")
	}
	if IsCompactionRequest([]byte(`{"input":[{"type":"message","role":"user","content":"hi"}]}`)) {
		t.Fatal("unexpected compaction request")
	}
}

func TestTranslateCompactionInputItems(t *testing.T) {
	own := encodeCompactSummary("prior summary text")
	foreign := "gAAAAforeignopaque"
	body := []byte(`{"input":[{"type":"compaction","encrypted_content":"` + own + `"},{"type":"compaction_summary","encrypted_content":"` + foreign + `"},{"type":"message","role":"user","content":"next"}]}`)
	out, changed := TranslateCompactionInputItems(body)
	if !changed {
		t.Fatal("expected changed")
	}
	m := decodePayload(t, out)
	input := m["input"].([]any)
	first := input[0].(map[string]any)
	if first["type"] != "message" || first["role"] != "user" {
		t.Fatalf("unexpected first item: %#v", first)
	}
	text := first["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "prior summary text") || !strings.HasPrefix(text, compactReplayHeader) {
		t.Fatalf("unexpected replay text: %q", text)
	}
	second := input[1].(map[string]any)
	text2 := second["content"].([]any)[0].(map[string]any)["text"].(string)
	if text2 != compactForeignPlacehol {
		t.Fatalf("unexpected foreign text: %q", text2)
	}

	out, changed = TranslateCompactionInputItems([]byte(`{"input":[{"type":"message","role":"user","content":"x"}]}`))
	if changed || strings.Contains(string(out), "compaction") {
		t.Fatalf("unexpected change: %s", out)
	}
}

func TestTransformCompactionEvents(t *testing.T) {
	st := &compactState{}
	done := TransformCompactPayload([]byte(`{"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"the summary"}]}}`), st)
	m := decodePayload(t, done)
	item := m["item"].(map[string]any)
	if item["type"] != "compaction" {
		t.Fatalf("expected compaction item, got %#v", item)
	}
	enc := item["encrypted_content"].(string)
	summary, ok := decodeCompactSummary(enc)
	if !ok || summary != "the summary" {
		t.Fatalf("unexpected encrypted content: %q", enc)
	}
	id := item["id"]

	completed := TransformCompactPayload([]byte(`{"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"the summary"}]}]}}`), st)
	mc := decodePayload(t, completed)
	out := mc["response"].(map[string]any)["output"].([]any)
	if len(out) != 1 {
		t.Fatalf("unexpected output len: %d", len(out))
	}
	got := out[0].(map[string]any)
	if got["id"] != id || got["encrypted_content"] != enc {
		t.Fatalf("completed output item mismatch: %#v vs %#v", got, item)
	}
}

func TestTransformCompactionUpstreamItemPreserved(t *testing.T) {
	st := &compactState{}
	raw := `{"type":"response.output_item.done","item":{"type":"compaction","id":"real","encrypted_content":"real"}}`
	out := TransformCompactPayload([]byte(raw), st)
	got := decodePayload(t, out)
	item := got["item"].(map[string]any)
	if item["type"] != "compaction" || item["id"] != "real" || item["encrypted_content"] != "real" {
		t.Fatalf("upstream compaction should pass through, got %#v", got)
	}
	if !st.upstreamCompaction || st.item != nil {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestCompactPayloadWithoutTrigger(t *testing.T) {
	if IsCompactionRequest([]byte(`{"stream":true,"input":[]}`)) {
		t.Fatal("no trigger expected")
	}
}
