package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
)

// defaultHealer implements the legacy three-step self-heal chain. The steps are
// tried in order on an upstream 400: unsupported JSON-Schema tool patterns,
// thinking pass-back blocks, then an empty Responses input array.
//
// Semantics that matter for the retry/failover state machine:
//   - a candidate gets at most one heal (the repaired body is resent to the
//     same upstream, consuming one retry slot);
//   - a 400 that is not a known signal is passed through to the client, it is
//     never a reason to fail over to another candidate;
//   - the repaired body only lives for the current candidate attempt.
type defaultHealer struct{}

var (
	toolPatternRejectRe  = regexp.MustCompile(`(?i)1210|is not a .{0,16}regex|invalid schema for function`)
	thinkingRejectRe     = regexp.MustCompile(`(?i)content\[\]\.thinking|thinking.{0,40}passed back|thinking mode must`)
	emptyInputRejectRe   = regexp.MustCompile(`(?i)input items array must not be empty|empty input messages`)
	unsupportedPatternRe = regexp.MustCompile(`\\[pP]\{|\(\?[=!]`)
)

// Heal implements Healer.
func (defaultHealer) Heal(ctx *RequestContext, _ *Candidate, status int, respBody []byte) []byte {
	if status != http.StatusBadRequest || ctx == nil || len(ctx.Body) == 0 {
		return nil
	}
	switch {
	case toolPatternRejectRe.Match(respBody):
		if out, ok := healToolPatterns(ctx.Body); ok {
			return out
		}
		if out, ok := healThinkingPassback(ctx.Body); ok {
			return out
		}
	case thinkingRejectRe.Match(respBody):
		if out, ok := healThinkingPassback(ctx.Body); ok {
			return out
		}
	case emptyInputRejectRe.Match(respBody):
		if out, ok := healEmptyInput(ctx.Body); ok {
			return out
		}
	}
	return nil
}

// healToolPatterns drops JSON-Schema "pattern" values that use regex features
// (e.g. `\[p` / lookahead) rejected by some upstreams. It only rewrites
// tools[].input_schema and tools[].parameters, matching the legacy stripper.
func healToolPatterns(body []byte) ([]byte, bool) {
	root, err := decodeJSONObject(body)
	if err != nil {
		return nil, false
	}
	tools, ok := root["tools"].([]any)
	if !ok || len(tools) == 0 {
		return nil, false
	}
	changed := false
	for _, item := range tools {
		tool, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if schema, ok := tool["input_schema"]; ok && stripUnsupportedPatterns(schema) {
			changed = true
		}
		if schema, ok := tool["parameters"]; ok && stripUnsupportedPatterns(schema) {
			changed = true
		}
	}
	if !changed {
		return nil, false
	}
	out, err := json.Marshal(root)
	if err != nil {
		return nil, false
	}
	return out, true
}

func stripUnsupportedPatterns(node any) bool {
	switch n := node.(type) {
	case map[string]any:
		changed := false
		if raw, ok := n["pattern"]; ok {
			if s, ok := raw.(string); ok && unsupportedPatternRe.MatchString(s) {
				delete(n, "pattern")
				changed = true
			}
		}
		for _, child := range n {
			if stripUnsupportedPatterns(child) {
				changed = true
			}
		}
		return changed
	case []any:
		changed := false
		for _, child := range n {
			if stripUnsupportedPatterns(child) {
				changed = true
			}
		}
		return changed
	default:
		return false
	}
}

// healThinkingPassback removes the top-level thinking request and any
// content[].thinking blocks from the replay history.
func healThinkingPassback(body []byte) ([]byte, bool) {
	root, err := decodeJSONObject(body)
	if err != nil {
		return nil, false
	}
	changed := false
	if _, ok := root["thinking"]; ok {
		delete(root, "thinking")
		changed = true
	}
	if messages, ok := root["messages"].([]any); ok {
		for _, item := range messages {
			msg, ok := item.(map[string]any)
			if !ok {
				continue
			}
			content, ok := msg["content"].([]any)
			if !ok {
				continue
			}
			kept := make([]any, 0, len(content))
			for _, block := range content {
				if bm, ok := block.(map[string]any); ok {
					if typ, _ := bm["type"].(string); typ == "thinking" {
						changed = true
						continue
					}
				}
				kept = append(kept, block)
			}
			msg["content"] = kept
		}
	}
	if !changed {
		return nil, false
	}
	out, err := json.Marshal(root)
	if err != nil {
		return nil, false
	}
	return out, true
}

// healEmptyInput injects a placeholder user message when a Responses request
// carries an empty input array.
func healEmptyInput(body []byte) ([]byte, bool) {
	root, err := decodeJSONObject(body)
	if err != nil {
		return nil, false
	}
	raw, ok := root["input"]
	if !ok {
		return nil, false
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) != 0 {
		return nil, false
	}
	root["input"] = []any{map[string]any{
		"type": "message",
		"role": "user",
		"content": []any{map[string]any{
			"type": "input_text",
			"text": "(空请求占位)",
		}},
	}}
	out, err := json.Marshal(root)
	if err != nil {
		return nil, false
	}
	return out, true
}

func decodeJSONObject(body []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	return root, nil
}
