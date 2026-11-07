package production

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
)

// Event is one extracted tool call or tool result. Call events carry Tool and
// the file/line deltas; result events are identified by Result=true with an
// empty Tool and backfill the outcome of the matching call (or apply_patch
// children through the "callid#n" prefix).
type Event struct {
	ToolID    string
	Tool      string
	FilePath  string
	Ext       string
	LinesAdd  int64
	LinesDel  int64
	Outcome   string
	ErrorKind string
	CmdClass  string
	Result    bool
}

// ExtractOptions carries the tracking configuration into the pure extractor.
type ExtractOptions struct {
	// FileTools adds custom tool names to the built-in file-tool set.
	FileTools map[string]bool
}

// ExtractEvents parses one upstream request/response body and returns the tool
// events found after cursor. It is pure (no I/O) and mirrors the legacy
// extractAnthropicEvents / extractResponsesEvents pair. The returned cursor is
// the number of parsed items already consumed and should be stored per session.
func ExtractEvents(protocol string, parsed map[string]any, cursor int, opts ExtractOptions) ([]Event, int) {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "responses":
		return extractResponses(parsed, cursor, opts)
	default:
		return extractAnthropic(parsed, cursor, opts)
	}
}

// extractAnthropic walks messages[].content[] (tool_use / tool_result blocks).
func extractAnthropic(parsed map[string]any, cursor int, opts ExtractOptions) ([]Event, int) {
	msgs := sliceOf(parsed["messages"])
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(msgs) {
		cursor = len(msgs)
	}
	var out []Event
	files := fileToolSet(opts)
	for _, raw := range msgs[cursor:] {
		msg := mapOf(raw)
		for _, block := range sliceOf(msg["content"]) {
			b := mapOf(block)
			switch strings.ToLower(stringOf(b["type"])) {
			case "tool_use":
				id := stringOf(b["id"])
				name := stringOf(b["name"])
				input := mapOf(b["input"])
				if evs := fileToolEvents(name, input, id, files, opts); len(evs) > 0 {
					out = append(out, evs...)
					continue
				}
				out = append(out, Event{ToolID: id, Tool: strings.ToLower(name), CmdClass: cmdClassFor(name, input)})
			case "tool_result":
				text := resultText(b["content"])
				outcome, kind := classifyResult(text, boolOf(b["is_error"]))
				out = append(out, Event{ToolID: stringOf(b["tool_use_id"]), Outcome: outcome, ErrorKind: kind, Result: true})
			}
		}
	}
	return out, len(msgs)
}

// extractResponses walks input[] (function_call / local_shell_call /
// custom_tool_call and the matching *_output items).
func extractResponses(parsed map[string]any, cursor int, opts ExtractOptions) ([]Event, int) {
	input := sliceOf(parsed["input"])
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(input) {
		cursor = len(input)
	}
	var out []Event
	files := fileToolSet(opts)
	for _, raw := range input[cursor:] {
		item := mapOf(raw)
		typ := strings.ToLower(stringOf(item["type"]))
		switch {
		case typ == "function_call":
			id := firstNonEmpty(stringOf(item["call_id"]), stringOf(item["id"]))
			name := stringOf(item["name"])
			inputMap := customToolInput(item["arguments"])
			if evs := fileToolEvents(name, inputMap, id, files, opts); len(evs) > 0 {
				out = append(out, evs...)
				continue
			}
			out = append(out, Event{ToolID: id, Tool: strings.ToLower(name), CmdClass: cmdClassFor(name, inputMap)})
		case typ == "local_shell_call":
			id := firstNonEmpty(stringOf(item["call_id"]), stringOf(item["id"]))
			action := mapOf(item["action"])
			command := commandText(action["command"])
			out = append(out, Event{ToolID: id, Tool: "local_shell", CmdClass: classifyCommand(command)})
		case typ == "custom_tool_call":
			id := firstNonEmpty(stringOf(item["call_id"]), stringOf(item["id"]))
			name := stringOf(item["name"])
			inputMap := customToolInput(item["input"])
			if evs := fileToolEvents(name, inputMap, id, files, opts); len(evs) > 0 {
				out = append(out, evs...)
				continue
			}
			out = append(out, Event{ToolID: id, Tool: strings.ToLower(name), CmdClass: cmdClassFor(name, inputMap)})
		case strings.HasSuffix(typ, "_output"):
			id := firstNonEmpty(stringOf(item["call_id"]), stringOf(item["id"]))
			text := stringOf(item["output"])
			if text == "" {
				text = resultText(item["content"])
			}
			outcome, kind := classifyResult(text, false)
			out = append(out, Event{ToolID: id, Outcome: outcome, ErrorKind: kind, Result: true})
		}
	}
	return out, len(input)
}

// fileToolEvents turns one file-tool call into events (one per patched file for
// apply_patch). It returns nil for non-file tools.
func fileToolEvents(name string, input map[string]any, callID string, files map[string]bool, opts ExtractOptions) []Event {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "apply_patch" || lower == "applypatch" || strings.Contains(firstString(input["patch"], input["input"], input["content"]), "*** Begin Patch") {
		text := firstString(input["patch"], input["input"], input["content"])
		return parseApplyPatch(text, callID)
	}
	if !files[lower] {
		return nil
	}
	path := firstString(input["file_path"], input["path"], input["notebook_path"])
	var add, del int64
	switch lower {
	case "edit", "str_replace", "str_replace_editor":
		oldText := firstString(input["old_string"])
		newText := firstString(input["new_string"])
		if newText == "" {
			newText = firstString(input["content"])
		}
		add, del = countLines(newText), countLines(oldText)
	case "multiedit", "multi_edit":
		for _, raw := range sliceOf(input["edits"]) {
			edit := mapOf(raw)
			add += countLines(firstString(edit["new_string"]))
			del += countLines(firstString(edit["old_string"]))
		}
	case "write", "write_file", "create_file":
		add = countLines(firstString(input["content"]))
	case "notebookedit", "notebook_edit":
		// Notebook cell edits are tracked as events but not as line deltas.
	}
	ext := extOf(path)
	return []Event{{ToolID: callID, Tool: lower, FilePath: path, LinesAdd: add, LinesDel: del, Ext: ext}}
}

// parseApplyPatch splits "*** Begin Patch" sections into one event per file.
func parseApplyPatch(text, callID string) []Event {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var out []Event
	idx := -1
	var cur *Event
	flush := func() {
		if cur != nil {
			out = append(out, *cur)
			cur = nil
		}
	}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "*** Update File:"):
			flush()
			idx++
			cur = &Event{ToolID: fmt.Sprintf("%s#%d", callID, idx), Tool: "apply_patch", FilePath: strings.TrimSpace(strings.TrimPrefix(trimmed, "*** Update File:"))}
		case strings.HasPrefix(trimmed, "*** Add File:"):
			flush()
			idx++
			cur = &Event{ToolID: fmt.Sprintf("%s#%d", callID, idx), Tool: "apply_patch", FilePath: strings.TrimSpace(strings.TrimPrefix(trimmed, "*** Add File:"))}
		case strings.HasPrefix(trimmed, "*** Delete File:"):
			flush()
			idx++
			cur = &Event{ToolID: fmt.Sprintf("%s#%d", callID, idx), Tool: "apply_patch", FilePath: strings.TrimSpace(strings.TrimPrefix(trimmed, "*** Delete File:"))}
		case strings.HasPrefix(trimmed, "*** Move to:"):
			if cur != nil {
				cur.FilePath = strings.TrimSpace(strings.TrimPrefix(trimmed, "*** Move to:"))
			}
		case cur != nil:
			if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
				cur.LinesAdd++
			} else if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
				cur.LinesDel++
			}
		}
	}
	flush()
	for i := range out {
		out[i].Ext = extOf(out[i].FilePath)
	}
	return out
}

// classifyResult decides outcome/error kind for a tool result.
func classifyResult(text string, isError bool) (string, string) {
	if isError {
		return "error", classifyError(text)
	}
	if exitCode, ok := exitCodeOf(text); ok && exitCode != 0 {
		return "error", "bash_fail"
	}
	lower := strings.ToLower(strings.TrimSpace(text))
	if strings.HasPrefix(lower, "error") || strings.HasPrefix(lower, "failed") {
		return "error", classifyError(text)
	}
	if strings.Contains(lower, "apply_patch") && (strings.Contains(lower, "error") || strings.Contains(lower, "failed")) {
		return "error", "tool_error"
	}
	return "ok", ""
}

// classifyError maps a failure message to a stable error kind.
func classifyError(text string) string {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "exit code:") || strings.Contains(lower, "exit code "):
		if code, ok := exitCodeOf(text); !ok || code != 0 {
			return "bash_fail"
		}
		return "tool_error"
	case strings.Contains(lower, "not found") || strings.Contains(lower, "does not exist") || strings.Contains(lower, "string to replace"):
		return "not_found"
	case strings.Contains(lower, "appears") && strings.Contains(lower, "times"), strings.Contains(lower, "found") && strings.Contains(lower, "matches"), strings.Contains(lower, "matches multiple"):
		return "ambiguous"
	case strings.Contains(lower, "assertionerror"), strings.Contains(lower, "tests fail"), strings.Contains(lower, "✗"):
		return "test_fail"
	default:
		return "tool_error"
	}
}

// exitCodeOf extracts "Exit code N" / "exit_code":N from result text.
func exitCodeOf(text string) (int, bool) {
	lower := strings.ToLower(text)
	marker := "exit code"
	if i := strings.Index(lower, marker); i >= 0 {
		rest := strings.TrimSpace(lower[i+len(marker):])
		rest = strings.TrimPrefix(rest, ":")
		rest = strings.TrimSpace(rest)
		n := 0
		digits := 0
		for _, r := range rest {
			if r < '0' || r > '9' {
				break
			}
			n = n*10 + int(r-'0')
			digits++
		}
		if digits > 0 {
			return n, true
		}
	}
	if strings.Contains(lower, `"exit_code"`) || strings.Contains(lower, `"exitcode"`) {
		var payload map[string]any
		if json.Unmarshal([]byte(text), &payload) == nil {
			for _, key := range []string{"exit_code", "exitCode"} {
				if v, ok := payload[key].(float64); ok {
					return int(v), true
				}
			}
		}
	}
	return 0, false
}

// classifyCommand labels a shell command (legacy classifyCommand).
func classifyCommand(command string) string {
	lower := strings.ToLower(command)
	switch {
	case strings.Contains(lower, "pytest") || strings.Contains(lower, "vitest") || strings.Contains(lower, "jest") ||
		strings.Contains(lower, "mocha") || strings.Contains(lower, "playwright") || strings.Contains(lower, "cargo test") ||
		containsWord(lower, "test"):
		return "test"
	case strings.Contains(lower, "make") || strings.Contains(lower, "gradle") || strings.Contains(lower, "webpack") ||
		strings.Contains(lower, "rollup") || strings.Contains(lower, "vite build") || strings.Contains(lower, "cargo build") ||
		strings.Contains(lower, "tsc") || strings.Contains(lower, "npm run build"):
		return "build"
	case strings.Contains(lower, "git "):
		return "git"
	case strings.Contains(lower, "eslint") || strings.Contains(lower, "ruff") || strings.Contains(lower, "golangci") || strings.Contains(lower, "lint"):
		return "lint"
	default:
		return "other"
	}
}

// cmdClassFor classifies shell tools; other tools return "".
func cmdClassFor(name string, input map[string]any) string {
	lower := strings.ToLower(name)
	for _, shell := range ShellTools {
		if lower == shell {
			return classifyCommand(firstString(input["command"], input["cmd"], input["script"]))
		}
	}
	return ""
}

// customToolInput normalises a function_call argument payload: free-form text,
// a JSON string, or an already-decoded object.
func customToolInput(v any) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		return x
	case string:
		var out map[string]any
		if json.Unmarshal([]byte(x), &out) == nil {
			return out
		}
		return map[string]any{"input": x}
	default:
		return map[string]any{}
	}
}

// fileToolSet merges built-in and custom file tools.
func fileToolSet(opts ExtractOptions) map[string]bool {
	out := make(map[string]bool, len(DefaultFileTools)+len(opts.FileTools))
	for _, t := range DefaultFileTools {
		out[t] = true
	}
	for t := range opts.FileTools {
		out[strings.ToLower(t)] = true
	}
	return out
}

// resultText flattens a tool_result content payload into text.
func resultText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var b strings.Builder
		for _, item := range x {
			if s, ok := item.(string); ok {
				b.WriteString(s)
				continue
			}
			m := mapOf(item)
			if text, ok := m["text"].(string); ok {
				b.WriteString(text)
			}
		}
		return b.String()
	default:
		return ""
	}
}

// commandText flattens a shell command value (string or argv array).
func commandText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, " ")
	default:
		return ""
	}
}

// countLines counts lines in a text payload ("" → 0).
func countLines(s string) int64 {
	if s == "" {
		return 0
	}
	return int64(strings.Count(s, "\n") + 1)
}

// extOf extracts the lowercase extension without a leading dot.
func extOf(path string) string {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(path)))
	return strings.TrimPrefix(ext, ".")
}

// validDateString reports whether s is a Beijing date.
func validDateString(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for i, r := range s {
		if i == 4 || i == 7 {
			continue
		}
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// --- generic JSON helpers ---------------------------------------------------

func mapOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func sliceOf(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

func stringOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func boolOf(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

// firstString returns the first non-empty string value.
func firstString(values ...any) string {
	for _, v := range values {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// containsWord is a coarse whole-word search used by command classification.
func containsWord(s, word string) bool {
	for i := 0; i+len(word) <= len(s); i++ {
		if s[i:i+len(word)] != word {
			continue
		}
		beforeOK := i == 0 || !isWordByte(s[i-1])
		afterOK := i+len(word) == len(s) || !isWordByte(s[i+len(word)])
		if beforeOK && afterOK {
			return true
		}
	}
	return false
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}
