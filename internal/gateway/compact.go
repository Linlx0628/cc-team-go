package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// Codex remote compaction v2 的网关侧双向翻译。
//
// 背景：codex 客户端要求压缩响应里恰好一个 output item 是 `type:"compaction"`
// （encrypted_content 必填）。第三方 Responses 兼容上游大多只回普通 message，
// 客户端会报 "remote compaction v2 expected exactly one compaction output item"。
// 网关在 WS compact 通道上做双向翻译：
//   - 请求侧：历史里回放的 compaction item → message（摘要原文取回，外部载荷给占位）
//   - 响应侧：把第一个带文本的非 compaction item 合成 compaction item；
//     同一响应的 output_item.done 与 response.completed 必须使用同一条目。
const (
	compactSummaryPrefix   = "ccteam1:"
	compactReplayHeader    = "此前对话已压缩为以下摘要：\n"
	compactForeignPlacehol = "(更早的对话上下文已被压缩,内容不可用)"
)

var compactItemTypes = map[string]bool{"compaction": true, "compaction_summary": true}

type compactState struct {
	count              int
	item               map[string]any
	upstreamCompaction bool
}

func compactItemText(item map[string]any) string {
	content, ok := item["content"]
	if !ok {
		return ""
	}
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, part := range v {
			switch p := part.(type) {
			case string:
				b.WriteString(p)
			case map[string]any:
				if text, ok := p["text"].(string); ok {
					b.WriteString(text)
				}
			}
		}
		return b.String()
	}
	return ""
}

func encodeCompactSummary(text string) string {
	return compactSummaryPrefix + base64.StdEncoding.EncodeToString([]byte(text))
}

func decodeCompactSummary(encrypted string) (string, bool) {
	if !strings.HasPrefix(encrypted, compactSummaryPrefix) {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(encrypted, compactSummaryPrefix))
	if err != nil {
		return "", false
	}
	return string(raw), true
}

// IsCompactionRequest reports whether the responses body is a remote compact
// request: input contains a `compaction_trigger` item.
func IsCompactionRequest(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return false
	}
	input, _ := obj["input"].([]any)
	for _, it := range input {
		if m, ok := it.(map[string]any); ok {
			if typ, _ := m["type"].(string); typ == "compaction_trigger" {
				return true
			}
		}
	}
	return false
}

// TranslateCompactionInputItems rewrites replayed compaction items into plain
// user messages the upstream can read. Returns the new body and whether it changed.
func TranslateCompactionInputItems(body []byte) ([]byte, bool) {
	if len(body) == 0 {
		return body, false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return body, false
	}
	input, _ := obj["input"].([]any)
	changed := false
	for i, it := range input {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := m["type"].(string)
		if !compactItemTypes[typ] {
			continue
		}
		text := compactForeignPlacehol
		if enc, _ := m["encrypted_content"].(string); enc != "" {
			if summary, ok := decodeCompactSummary(enc); ok {
				text = compactReplayHeader + summary
			}
		}
		input[i] = map[string]any{
			"type":    "message",
			"role":    "user",
			"content": []any{map[string]any{"type": "input_text", "text": text}},
		}
		changed = true
	}
	if !changed {
		return body, false
	}
	obj["input"] = input
	out, err := json.Marshal(obj)
	if err != nil {
		return body, false
	}
	return out, true
}

func compactItemID(text string) string {
	sum := sha256.Sum256([]byte(text + "|0"))
	return "cmp_" + hex.EncodeToString(sum[:6])
}

func synthesizeCompactionItem(item map[string]any) map[string]any {
	text := compactItemText(item)
	return map[string]any{
		"type":              "compaction",
		"id":                compactItemID(text),
		"encrypted_content": encodeCompactSummary(text),
	}
}

// transformCompactSSEEvent mutates one decoded SSE event for the client.
func transformCompactSSEEvent(ev map[string]any, st *compactState) map[string]any {
	if ev == nil || st == nil {
		return ev
	}
	switch typ, _ := ev["type"].(string); typ {
	case "response.output_item.done":
		item, ok := ev["item"].(map[string]any)
		if !ok {
			return ev
		}
		itemType, _ := item["type"].(string)
		if compactItemTypes[itemType] {
			st.count++
			st.upstreamCompaction = true
			return ev
		}
		if st.item == nil && !st.upstreamCompaction && strings.TrimSpace(compactItemText(item)) != "" {
			st.item = synthesizeCompactionItem(item)
			st.count++
			ev["item"] = st.item
		}
		return ev
	case "response.completed":
		resp, ok := ev["response"].(map[string]any)
		if !ok {
			return ev
		}
		output, ok := resp["output"].([]any)
		if !ok {
			return ev
		}
		for _, it := range output {
			if m, ok := it.(map[string]any); ok {
				if t, _ := m["type"].(string); compactItemTypes[t] {
					if st.count < 1 {
						st.count = 1
					}
					st.upstreamCompaction = true
					return ev
				}
			}
		}
		if st.upstreamCompaction {
			return ev
		}
		idx := -1
		for i, it := range output {
			if m, ok := it.(map[string]any); ok && strings.TrimSpace(compactItemText(m)) != "" {
				idx = i
				break
			}
		}
		if idx < 0 {
			return ev
		}
		if st.item == nil {
			st.item = synthesizeCompactionItem(output[idx].(map[string]any))
			st.count++
		}
		next := append([]any(nil), output...)
		next[idx] = st.item
		resp["output"] = next
		return ev
	}
	return ev
}

// TransformCompactPayload transforms one SSE data payload (JSON bytes).
func TransformCompactPayload(payload []byte, st *compactState) []byte {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var ev map[string]any
	if err := dec.Decode(&ev); err != nil {
		return payload
	}
	before, _ := json.Marshal(ev)
	_ = before
	ev = transformCompactSSEEvent(ev, st)
	out, err := json.Marshal(ev)
	if err != nil {
		return payload
	}
	return out
}
