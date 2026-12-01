package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// extractSessionSignal mirrors the legacy sticky-session key extraction:
// explicit session headers, then prompt_cache_key, then a digest of the first
// turn. It returns "" when no stable signal exists.
func extractSessionSignal(protocol config.Protocol, r *http.Request, meta bodyInfo, now time.Time) string {
	headerNames := []string{"Session-Id", "Session_Id", "X-Session-Id", "X-Claude-Code-Session-Id"}
	for _, name := range headerNames {
		if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
			return "hdr:" + truncate(v, 128)
		}
	}
	if v := strings.TrimSpace(meta.PromptCacheKey); v != "" {
		return "pck:" + truncate(v, 128)
	}
	if protocol == config.ProtocolResponses {
		first := firstInputItem(meta.Input)
		if first == nil && len(meta.Instructions) == 0 {
			return ""
		}
		return "dig:" + shortDigest(map[string]any{
			"instructions": rawToAny(meta.Instructions),
			"first":        first,
		})
	}
	first := firstMessage(meta.Messages)
	if first == nil && len(meta.System) == 0 {
		return ""
	}
	return "dig:" + shortDigest(map[string]any{
		"system": rawToAny(meta.System),
		"first":  first,
	})
}

// extractClientSignal mirrors the legacy client fingerprint: originator header,
// then the first product token of User-Agent, then x-app.
// extractProjectSignal reads the optional X-CC-Project attribution header.
// Values are free-form labels injected by the setup scripts (max 120 chars).
func extractProjectSignal(r *http.Request) string {
	for _, name := range []string{"X-CC-Project", "X-Project", "X-CC-Repo"} {
		if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
			v = strings.ReplaceAll(v, "\n", " ")
			if runes := []rune(v); len(runes) > 120 {
				v = string(runes[:120])
			}
			return v
		}
	}
	return ""
}

func extractClientSignal(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("Originator")); v != "" {
		return truncate(v, 128)
	}
	if ua := strings.TrimSpace(r.Header.Get("User-Agent")); ua != "" {
		first := ua
		if idx := strings.IndexAny(first, " ("); idx > 0 {
			first = first[:idx]
		}
		if idx := strings.IndexByte(first, '/'); idx > 0 {
			first = first[:idx]
		}
		if first = strings.TrimSpace(first); first != "" {
			return truncate(first, 64)
		}
	}
	if v := strings.TrimSpace(r.Header.Get("X-App")); v != "" {
		return truncate(v, 128)
	}
	return "unknown"
}

// classifyRequestTurn reports whether the last turn is a tool-result replay or
// a user message.
func classifyRequestTurn(protocol config.Protocol, meta bodyInfo) string {
	if protocol == config.ProtocolResponses {
		items := decodeRawArray(meta.Input)
		if len(items) == 0 {
			return "user"
		}
		var last struct {
			Type string `json:"type"`
			Role string `json:"role"`
		}
		if err := json.Unmarshal(items[len(items)-1], &last); err != nil {
			return "user"
		}
		switch last.Type {
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
			return "tool"
		case "message":
			if last.Role == "user" {
				return "user"
			}
		}
		return "user"
	}
	if len(meta.Messages) == 0 {
		return "user"
	}
	var last struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(meta.Messages[len(meta.Messages)-1], &last); err != nil {
		return "user"
	}
	if last.Role != "user" {
		return "user"
	}
	if len(last.Content) == 0 {
		return "user"
	}
	if last.Content[0] == '"' {
		return "user"
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(last.Content, &blocks); err != nil {
		return "user"
	}
	for _, block := range blocks {
		if block.Type == "tool_result" {
			return "tool"
		}
	}
	return "user"
}

func shortDigest(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

func rawToAny(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	return v
}

func decodeRawArray(raw json.RawMessage) []json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	return items
}

func firstInputItem(raw json.RawMessage) any {
	items := decodeRawArray(raw)
	if len(items) == 0 {
		return rawToAny(raw)
	}
	var v any
	if err := json.Unmarshal(items[0], &v); err != nil {
		return nil
	}
	return v
}

func firstMessage(messages []json.RawMessage) any {
	if len(messages) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(messages[0], &v); err != nil {
		return nil
	}
	return v
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
