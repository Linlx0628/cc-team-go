package review

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Report parsing (port of lib/code-review-ocr.mjs readReport/parseCoverage).
// Fidelity notes that matter:
//   - the only authoritative success literal is "complete"; unknown statuses map
//     to completed_with_errors and the cursor still advances
//   - comments whose `thinking` is shorter than 80 chars (after trim) are dropped
//     mechanically; if ALL comments are dropped and there were >=2, the filter is
//     skipped (engine version that does not fill the field)
//   - coverage counts are ARRAY LENGTHS, never scalars; absent manifest.coverage
//     yields nil (never fabricated zeros)

// ReportMaxBytes mirrors the old 32 MiB report size cap.
const ReportMaxBytes = 32 * 1024 * 1024

// MinThinkingChars is the mechanical "did you actually investigate" threshold.
const MinThinkingChars = 80

// StatusMap maps the engine's status vocabulary onto our run statuses.
var StatusMap = map[string]Status{
	"complete":                StatusSuccess,
	"success":                 StatusSuccess,
	"completed_with_warnings": StatusWarnings,
	"completed_with_errors":   StatusErrors,
	"partial":                 StatusPartial,
	"skipped":                 StatusSkipped,
	"failed":                  StatusFailed,
	"canceled":                StatusCanceled,
	"timeout":                 StatusTimeout,
}

// MapEngineStatus maps an engine status literal, defaulting to
// completed_with_errors (orange warning, cursor still advances).
func MapEngineStatus(s string) Status {
	if st, ok := StatusMap[s]; ok {
		return st
	}
	return StatusErrors
}

// ReadReport validates and parses the engine report file. Path escape, symlink
// and size checks mirror the old readReport.
func ReadReport(workspaceRoot, outPath string) (*Report, error) {
	root, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("评审输出路径越出工作区")
	}
	resolved, err := filepath.Abs(outPath)
	if err != nil || !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
		return nil, fmt.Errorf("评审输出路径越出工作区")
	}
	st, err := os.Lstat(resolved)
	if err != nil {
		return nil, fmt.Errorf("评审输出不可用: %v", err)
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("评审输出是符号链接,拒绝读取")
	}
	if st.Size() > ReportMaxBytes {
		return nil, fmt.Errorf("评审输出超过上限(%d 字节)", st.Size())
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return nil, fmt.Errorf("评审输出不可用: %v", err)
	}
	rep, err := ParseReport(raw)
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// ParseReport parses the raw engine JSON (pure function; used by tests).
func ParseReport(rawBytes []byte) (*Report, error) {
	var raw map[string]any
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, fmt.Errorf("评审输出不是合法 JSON: %v", err)
	}
	rep := &Report{
		Raw:     append(json.RawMessage(nil), rawBytes...),
		Status:  MapEngineStatus(asString(raw["status"])),
		Summary: parseSummary(objVal(raw["summary"])),
		LLM:     parseLLM(objVal(raw["llm"])),
		Files:   extractFiles(raw),
	}
	if rep.ToolCalls = normalizeToolCalls(raw["tool_calls"]); rep.ToolCalls != nil {
		// kept for symmetry
	}
	if s, ok := raw["session_id"].(string); ok {
		rep.SessionID = s
	}
	if s, ok := raw["message"].(string); ok {
		rep.Message = s
	}
	for _, w := range asArray(raw["warnings"]) {
		if b, err := json.Marshal(w); err == nil {
			rep.Warnings = append(rep.Warnings, b)
		}
	}
	rep.Coverage = parseCoverage(raw)

	// Mechanical comment filter + safety valve.
	rawComments := asArray(raw["comments"])
	kept := make([]OCRComment, 0, len(rawComments))
	for _, c := range rawComments {
		cm := objVal(c)
		body := strings.TrimSpace(asString(cm["content"]))
		think := strings.TrimSpace(asString(cm["thinking"]))
		if body == "" || utf16Len(think) < MinThinkingChars {
			rep.DroppedComments++
			continue
		}
		kept = append(kept, toOCRComment(cm))
	}
	rep.FilterSkipped = len(rawComments) >= 2 && len(kept) == 0
	if rep.FilterSkipped {
		rep.DroppedComments = 0
		kept = kept[:0]
		for _, c := range rawComments {
			kept = append(kept, toOCRComment(objVal(c)))
		}
	}
	rep.Comments = kept
	return rep, nil
}

func toOCRComment(cm map[string]any) OCRComment {
	c := OCRComment{
		Path:           asString(cm["path"]),
		Content:        asString(cm["content"]),
		ExistingCode:   asString(cm["existing_code"]),
		SuggestionCode: asString(cm["suggestion_code"]),
		Thinking:       asString(cm["thinking"]),
	}
	if n, ok := asNumber(cm["start_line"]); ok {
		c.StartLine = &n
	}
	if n, ok := asNumber(cm["end_line"]); ok {
		c.EndLine = &n
	}
	return c
}

func parseSummary(s map[string]any) Summary {
	if s == nil {
		return Summary{}
	}
	get := func(k string) int64 {
		n, _ := asNumber(s[k])
		return n
	}
	sm := Summary{
		InputTokens:      get("input_tokens"),
		OutputTokens:     get("output_tokens"),
		CacheReadTokens:  get("cache_read_tokens"),
		CacheWriteTokens: get("cache_write_tokens"),
		TotalTokens:      get("total_tokens"),
		Elapsed:          asString(s["elapsed"]),
	}
	if b, ok := s["budget_exceeded"].(bool); ok {
		sm.BudgetExceeded = b
	}
	if n, ok := asNumber(s["files_reviewed"]); ok {
		sm.FilesReviewed = int(n)
	}
	return sm
}

func parseLLM(m map[string]any) LLMInfo {
	if m == nil {
		return LLMInfo{}
	}
	return LLMInfo{Provider: asString(m["provider"]), Model: asString(m["model"])}
}

func extractFiles(raw map[string]any) []string {
	var out []string
	seen := map[string]bool{}
	for _, g := range asArray(raw["groups"]) {
		gm := objVal(g)
		list := asArray(gm["files"])
		if len(list) == 0 {
			if label := strings.TrimSpace(asString(gm["label"])); label != "" {
				list = []any{label}
			}
		}
		for _, f := range list {
			p := strings.TrimSpace(asString(f))
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, sliceChars(p, 512))
			if len(out) >= 500 {
				return out
			}
		}
	}
	return out
}

func normalizeToolCalls(v any) *ToolCalls {
	tc, ok := v.(map[string]any)
	if !ok || tc == nil {
		return nil
	}
	out := &ToolCalls{ByTool: map[string]int{}}
	if n, ok := asNumber(tc["total"]); ok {
		out.Total = int(n)
	}
	if by, ok := tc["by_tool"].(map[string]any); ok {
		for k, val := range by {
			n, ok := asNumber(val)
			if !ok || n <= 0 {
				continue
			}
			out.ByTool[sliceChars(k, 40)] = int(n)
		}
	}
	if n, ok := asNumber(tc["failure"]); ok {
		out.Failure = int(n)
	}
	return out
}

// IsBudgetWarning mirrors old isBudgetWarning: type is not a stable field, so
// also check whether the message mentions "budget".
func IsBudgetWarning(raw json.RawMessage) bool {
	var w map[string]any
	if err := json.Unmarshal(raw, &w); err != nil {
		return false
	}
	if asString(w["type"]) == "token_budget_reached" {
		return true
	}
	return strings.Contains(strings.ToLower(asString(w["message"])), "budget")
}

// WarnText is the human-facing text of one warning (string or .message).
func WarnText(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	if m, ok := v.(map[string]any); ok {
		return strings.TrimSpace(asString(m["message"]))
	}
	return ""
}

func parseCoverage(raw map[string]any) *Coverage {
	m, _ := raw["manifest"].(map[string]any)
	if m == nil {
		return nil
	}
	cov, _ := m["coverage"].(map[string]any)
	if cov == nil {
		return nil
	}
	_, selOK := cov["selected"].([]any)
	_, doneOK := cov["completed"].([]any)
	_, failOK := cov["failed"].([]any)
	if !selOK && !doneOK && !failOK {
		return nil
	}
	selected := asArray(cov["selected"])
	completed := asArray(cov["completed"])
	failed := asArray(cov["failed"])

	sampleIn := make([]CoverageSample, 0, 10)
	for i, f := range failed {
		if i >= 10 {
			break
		}
		fm := objVal(f)
		s := CoverageSample{Path: sliceChars(asString(fm["path"]), 512)}
		if c := strings.TrimSpace(asString(fm["classification"])); c != "" {
			s.Classification = sliceChars(c, 60)
		}
		if r := strings.TrimSpace(asString(fm["reason"])); r != "" {
			s.Reason = sliceChars(r, 300)
		}
		sampleIn = append(sampleIn, s)
	}
	byClass := map[string]int{}
	reasons := map[string]int{}
	for _, f := range failed {
		fm := objVal(f)
		cls := sliceChars(asStringOr(fm["classification"], "unknown"), 60)
		byClass[cls]++
		if r := sliceChars(asString(fm["reason"]), 300); r != "" {
			reasons[r]++
		}
	}
	covOut := &Coverage{
		Selected:       len(selected),
		Completed:      len(completed),
		Reused:         len(asArray(cov["reused"])),
		Failed:         len(failed),
		Waived:         len(asArray(cov["waived"])),
		ByClass:        capCountMap(byClass, 12),
		Reasons:        capCountMap(reasons, 8),
		Sample:         trimByJSONLen(sampleIn, 4096),
		BudgetExceeded: truthy(objVal(raw["summary"])["budget_exceeded"]),
	}
	for _, f := range completed {
		if p := sliceChars(asString(objVal(f)["path"]), 512); p != "" {
			covOut.CompletedPaths = append(covOut.CompletedPaths, p)
		}
	}
	covOut.CompletedPaths = trimByJSONLen(covOut.CompletedPaths, 8192)
	if v := asString(m["terminal_state"]); v != "" {
		covOut.TerminalState = sliceChars(v, 40)
	}
	if s, ok := raw["message"].(string); ok {
		covOut.EngineMessage = sliceChars(s, 500)
	}
	if exec, ok := m["execution"].(map[string]any); ok {
		if v := asString(exec["ocr_version"]); v != "" {
			covOut.OCRVersion = sliceChars(v, 40)
		}
	}
	for _, w := range asArray(raw["warnings"]) {
		b, err := json.Marshal(w)
		if err != nil || !IsBudgetWarning(b) {
			continue
		}
		covOut.BudgetNotice = sliceChars(WarnText(b), 500)
		break
	}
	return covOut
}

// capCountMap keeps at most maxKeys entries (highest counts first, stable for
// ties) and folds the rest into "其它" (old capMap).
func capCountMap(mp map[string]int, maxKeys int) map[string]int {
	if len(mp) <= maxKeys {
		return mp
	}
	keys := make([]string, 0, len(mp))
	for k := range mp {
		keys = append(keys, k)
	}
	// Stable sort by count desc (insertion order is not preserved for Go maps;
	// ties are inherently unstable here, which only affects display grouping).
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && mp[keys[j]] > mp[keys[j-1]]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	out := map[string]int{}
	rest := 0
	for i, k := range keys {
		if i < maxKeys {
			out[k] = mp[k]
			continue
		}
		rest += mp[k]
	}
	if rest > 0 {
		out["其它"] = rest
	}
	return out
}

// trimByJSONLen pops entries until the JSON representation fits maxLen
// (character count, matching the old JSON.stringify(...).length budget).
func trimByJSONLen[T any](in []T, maxLen int) []T {
	out := append([]T(nil), in...)
	for len(out) > 0 {
		b, err := json.Marshal(out)
		if err == nil && utf16Len(string(b)) <= maxLen {
			break
		}
		out = out[:len(out)-1]
	}
	return out
}

// ---- generic JSON helpers (tolerant, mirroring JS coercion habits) ----

func objVal(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asArray(v any) []any {
	a, _ := v.([]any)
	return a
}

func asString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(s, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(s)
	case json.Number:
		return s.String()
	default:
		return fmt.Sprint(s)
	}
}

func asStringOr(v any, def string) string {
	s, ok := v.(string)
	if !ok || s == "" {
		if v == nil {
			return def
		}
		return asString(v)
	}
	return s
}

func asNumber(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return int64(f), true
	}
	return 0, false
}

func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		return t != ""
	default:
		return true
	}
}

// utf16Len matches JavaScript's String#length for the slicing rules below.
func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// sliceChars truncates s to at most n UTF-16 code units (JS String#slice).
func sliceChars(s string, n int) string {
	if utf16Len(s) <= n {
		return s
	}
	runes := []rune(s)
	units := 0
	for i, r := range runes {
		u := 1
		if r > 0xffff {
			u = 2
		}
		if units+u > n {
			return string(runes[:i])
		}
		units += u
	}
	return s
}
