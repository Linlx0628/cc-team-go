package golden

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// clientHeaderAllow is the set of response headers whose values are part of the
// client-visible contract. Everything else (security headers, Date, Server, …)
// is intentionally ignored.
var clientHeaderAllow = []string{
	"content-type",
	"content-encoding",
	"cache-control",
	"connection",
	"retry-after",
	"x-cc-points-reset",
	"x-proxy-retry",
}

// upstreamHeaderAllow is the set of request headers compared on upstream calls.
// user-agent is excluded because the replay client is Go while the recorder
// client was Node (the gateway forwards whichever is present).
var upstreamHeaderAllow = []string{
	"authorization",
	"x-api-key",
	"content-type",
	"accept",
	"anthropic-version",
	"anthropic-beta",
	"openai-beta",
	"x-session-id",
	"session-id",
	"session_id",
	"x-claude-code-session-id",
	"prompt_cache_key",
	"x-app",
}

func normalizeHeaders(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	return out
}

// mediaType strips parameters (charset, boundary, …) from a Content-Type value.
func mediaType(value string) string {
	if idx := strings.IndexByte(value, ';'); idx >= 0 {
		return strings.ToLower(strings.TrimSpace(value[:idx]))
	}
	return strings.ToLower(strings.TrimSpace(value))
}

// headerDiffs compares the allowlisted headers. A header that the legacy
// gateway sent must also be present with the same value on the Go response;
// Content-Type only has its media type compared (charset is not contractual).
// A header present on the Go response but absent on the legacy one is reported
// only when the legacy response had a body-carrying expectation (we do not want
// transport-added headers to fail the suite).
func headerDiffs(expected, actual map[string]string, allow []string) []string {
	exp := normalizeHeaders(expected)
	act := normalizeHeaders(actual)
	var diffs []string
	for _, name := range allow {
		want, ok := exp[name]
		if !ok {
			continue
		}
		if name == "content-type" {
			if got, exists := act[name]; !exists || mediaType(got) != mediaType(want) {
				diffs = append(diffs, fmt.Sprintf("header %s: expected %q, got %q", name, want, act[name]))
			}
			continue
		}
		got, exists := act[name]
		if !exists || got != want {
			diffs = append(diffs, fmt.Sprintf("header %s: expected %q, got %q", name, want, got))
		}
	}
	return diffs
}

// bodyDiffs compares a response body. JSON bodies are compared semantically
// (key order and number formatting are not contractual); SSE bodies are
// compared after normalising line endings; everything else must match exactly.
// Non-contractual normalisations are returned as notes, not as differences.
func bodyDiffs(expected, actual, contentType string) (diffs, notes []string) {
	if expected == actual {
		return nil, nil
	}
	if looksLikeSSE(contentType, expected) || looksLikeSSE(contentType, actual) {
		if normalizeSSE(expected) == normalizeSSE(actual) {
			return nil, []string{"sse-normalized"}
		}
		return []string{diffPreview("body (SSE)", normalizeSSE(expected), normalizeSSE(actual))}, nil
	}
	want, wantOK := canonicalJSON([]byte(expected))
	got, gotOK := canonicalJSON([]byte(actual))
	if wantOK && gotOK {
		if reflect.DeepEqual(want, got) {
			return nil, []string{"json-reserialized"}
		}
		return []string{diffPreview("body (JSON)", prettyJSON(want), prettyJSON(got))}, nil
	}
	return []string{diffPreview("body", expected, actual)}, nil
}

// modelsBodyDiffs compares a /v1/models body, treating the catalog order as
// non-contractual (the legacy gateway preserves config order, the Go one sorts).
func modelsBodyDiffs(expected, actual string) (diffs, notes []string) {
	if expected == actual {
		return nil, nil
	}
	want, wantOK := canonicalJSON([]byte(expected))
	got, gotOK := canonicalJSON([]byte(actual))
	if !wantOK || !gotOK {
		return []string{diffPreview("models body", expected, actual)}, nil
	}
	if reflect.DeepEqual(sortModelList(want), sortModelList(got)) {
		return nil, []string{"models-order-normalized"}
	}
	return []string{diffPreview("models body", prettyJSON(sortModelList(want)), prettyJSON(sortModelList(got)))}, nil
}

func looksLikeSSE(contentType, body string) bool {
	if mediaType(contentType) == "text/event-stream" {
		return true
	}
	trimmed := strings.TrimSpace(body)
	return strings.HasPrefix(trimmed, "event:") || strings.HasPrefix(trimmed, "data:") || strings.HasPrefix(trimmed, ":")
}

// normalizeSSE normalises line endings and trailing whitespace while preserving
// event order and payload bytes.
func normalizeSSE(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

func canonicalJSON(raw []byte) (any, bool) {
	var value any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	return value, true
}

// sortModelList sorts a {"object":"list","data":[{id:"…"}]} payload by id.
func sortModelList(value any) any {
	root, ok := value.(map[string]any)
	if !ok {
		return value
	}
	data, ok := root["data"].([]any)
	if !ok {
		return value
	}
	sorted := make([]any, len(data))
	copy(sorted, data)
	sort.SliceStable(sorted, func(i, j int) bool {
		left, _ := sorted[i].(map[string]any)
		right, _ := sorted[j].(map[string]any)
		leftID, _ := left["id"].(string)
		rightID, _ := right["id"].(string)
		return leftID < rightID
	})
	clone := make(map[string]any, len(root))
	for key, val := range root {
		clone[key] = val
	}
	clone["data"] = sorted
	return clone
}

func prettyJSON(value any) string {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Sprintf("%v", value)
	}
	return string(raw)
}

// diffPreview renders a compact expected/actual diff (first differing lines).
func diffPreview(label, expected, actual string) string {
	expLines := strings.Split(strings.TrimRight(expected, "\n"), "\n")
	actLines := strings.Split(strings.TrimRight(actual, "\n"), "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "%s mismatch (expected %d bytes, got %d bytes)\n", label, len(expected), len(actual))
	max := len(expLines)
	if len(actLines) > max {
		max = len(actLines)
	}
	shown := 0
	for i := 0; i < max && shown < 12; i++ {
		var expLine, actLine string
		if i < len(expLines) {
			expLine = expLines[i]
		}
		if i < len(actLines) {
			actLine = actLines[i]
		}
		if expLine == actLine {
			continue
		}
		fmt.Fprintf(&b, "  line %d:\n    - %s\n    + %s\n", i+1, truncate(expLine, 300), truncate(actLine, 300))
		shown++
	}
	if shown == 0 {
		fmt.Fprintf(&b, "  prefix: expected %q, got %q", truncate(expected, 300), truncate(actual, 300))
	}
	return b.String()
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "…<truncated>"
}
