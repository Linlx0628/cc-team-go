package production

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// SummaryRow is one member's production-quality aggregate for a date range
// (legacy productionSummary). Rates are nil when the denominator is zero.
type SummaryRow struct {
	UserKey       string   `json:"user_key"`
	UserName      string   `json:"user_name"`
	ToolCalls     int64    `json:"tool_calls"`
	EditCount     int64    `json:"edit_count"`
	LinesAdd      int64    `json:"lines_add"`
	LinesDel      int64    `json:"lines_del"`
	Files         int64    `json:"files"`
	EditErrors    int64    `json:"edit_errors"`
	VerifyRuns    int64    `json:"verify_runs"`
	OutputTokens  int64    `json:"output_tokens"`
	NetLines      int64    `json:"net_lines"`
	FailRate      *float64 `json:"fail_rate"`
	RewriteRate   *float64 `json:"rewrite_rate"`
	VerifyDensity *float64 `json:"verify_density"`
	TokenPerLine  *float64 `json:"token_per_line"`
}

// ZeroOutputMember has model usage but no tool events in the range.
type ZeroOutputMember struct {
	UserKey      string `json:"user_key"`
	UserName     string `json:"user_name"`
	OutputTokens int64  `json:"output_tokens"`
}

// SummaryResult is the /api/production/summary payload.
type SummaryResult struct {
	From       string             `json:"from"`
	To         string             `json:"to"`
	Rows       []SummaryRow       `json:"rows"`
	ZeroOutput []ZeroOutputMember `json:"zeroOutput"`
}

type dayRow struct {
	Date      string `json:"date"`
	LinesAdd  int64  `json:"la"`
	LinesDel  int64  `json:"ld"`
	Edits     int64  `json:"edits"`
	EditError int64  `json:"errs"`
}

type fileRow struct {
	Path     string `json:"path"`
	Edits    int64  `json:"edits"`
	LinesAdd int64  `json:"lines_add"`
}

type languageRow struct {
	Ext      string `json:"ext"`
	LinesAdd int64  `json:"lines_add"`
	Edits    int64  `json:"edits"`
}

type toolRow struct {
	Tool     string `json:"tool"`
	Calls    int64  `json:"calls"`
	Edits    int64  `json:"file_edits"`
	LinesAdd int64  `json:"lines_add"`
}

// UserReportResult is the /api/production/user/{key} payload.
type UserReportResult struct {
	UserKey   string        `json:"user_key"`
	UserName  string        `json:"user_name"`
	From      string        `json:"from"`
	To        string        `json:"to"`
	Totals    SummaryRow    `json:"totals"`
	Days      []dayRow      `json:"days"`
	Files     []fileRow     `json:"files"`
	Languages []languageRow `json:"languages"`
	Tools     []toolRow     `json:"tools"`
}

// Summary aggregates tool_events + usage_daily per member for the range.
func (s *Service) Summary(ctx context.Context, from, to string) (SummaryResult, error) {
	settings, err := s.Settings(ctx)
	if err != nil {
		return SummaryResult{}, err
	}
	start, end, err := utcBounds(from, to)
	if err != nil {
		return SummaryResult{}, err
	}
	fileTools := fileToolSet(ExtractOptions{FileTools: settingsToolSet(settings)})

	q := `SELECT user_key, COALESCE(user_name, ''), tool, COALESCE(ext, ''), COALESCE(cmd_class, ''),
		COALESCE(outcome, ''), lines_add, lines_del, COALESCE(file_path, '')
		FROM tool_events WHERE time >= ? AND time < ?`
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), start, end)
	if err != nil {
		return SummaryResult{}, fmt.Errorf("production: summary query: %w", err)
	}
	defer rs.Close()

	rows := map[string]*SummaryRow{}
	files := map[string]map[string]bool{}
	for rs.Next() {
		var key, name, tool, ext, cmdClass, outcome, path string
		var linesAdd, linesDel int64
		if err := rs.Scan(&key, &name, &tool, &ext, &cmdClass, &outcome, &linesAdd, &linesDel, &path); err != nil {
			return SummaryResult{}, fmt.Errorf("production: summary scan: %w", err)
		}
		row := rows[key]
		if row == nil {
			row = &SummaryRow{UserKey: key, UserName: name}
			rows[key] = row
			files[key] = map[string]bool{}
		}
		if name != "" {
			row.UserName = name
		}
		row.ToolCalls++
		if isCodeFile(tool, ext, fileTools) {
			row.EditCount++
			row.LinesAdd += linesAdd
			row.LinesDel += linesDel
			if path != "" {
				files[key][path] = true
			}
			if outcome == "error" {
				row.EditErrors++
			}
		}
		if cmdClass == "test" || cmdClass == "lint" {
			row.VerifyRuns++
		}
	}

	usage, err := s.usageByUser(ctx, from, to)
	if err != nil {
		return SummaryResult{}, err
	}
	result := SummaryResult{From: from, To: to}
	for key, row := range rows {
		row.Files = int64(len(files[key]))
		row.OutputTokens = usage[key]
		row.NetLines = row.LinesAdd - row.LinesDel
		row.FailRate = rateOrNil(row.EditErrors, row.EditCount)
		row.RewriteRate = ratioOrNil(row.LinesDel, row.LinesAdd)
		row.VerifyDensity = ratioOrNil(row.VerifyRuns, row.EditCount)
		if row.NetLines > 0 {
			row.TokenPerLine = ratioOrNil(row.OutputTokens, row.NetLines)
		}
		result.Rows = append(result.Rows, *row)
	}
	sort.Slice(result.Rows, func(i, j int) bool {
		if result.Rows[i].OutputTokens != result.Rows[j].OutputTokens {
			return result.Rows[i].OutputTokens > result.Rows[j].OutputTokens
		}
		return result.Rows[i].UserKey < result.Rows[j].UserKey
	})
	for key, tokens := range usage {
		if _, ok := rows[key]; ok {
			continue
		}
		result.ZeroOutput = append(result.ZeroOutput, ZeroOutputMember{UserKey: key, UserName: s.userName(ctx, key), OutputTokens: tokens})
	}
	sort.Slice(result.ZeroOutput, func(i, j int) bool { return result.ZeroOutput[i].OutputTokens > result.ZeroOutput[j].OutputTokens })
	if result.Rows == nil {
		result.Rows = []SummaryRow{}
	}
	if result.ZeroOutput == nil {
		result.ZeroOutput = []ZeroOutputMember{}
	}
	return result, nil
}

// UserReport returns the per-member drill-down payload.
func (s *Service) UserReport(ctx context.Context, userKey, from, to string) (UserReportResult, error) {
	settings, err := s.Settings(ctx)
	if err != nil {
		return UserReportResult{}, err
	}
	start, end, err := utcBounds(from, to)
	if err != nil {
		return UserReportResult{}, err
	}
	fileTools := fileToolSet(ExtractOptions{FileTools: settingsToolSet(settings)})
	out := UserReportResult{UserKey: userKey, From: from, To: to, Days: []dayRow{}, Files: []fileRow{}, Languages: []languageRow{}, Tools: []toolRow{}}

	q := fmt.Sprintf(`SELECT COALESCE(user_name, ''), COALESCE(%s, ''), tool, COALESCE(ext, ''), COALESCE(cmd_class, ''),
		COALESCE(outcome, ''), lines_add, lines_del, COALESCE(file_path, '')
		FROM tool_events WHERE user_key = ? AND time >= ? AND time < ?`, s.dayExpr())
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), userKey, start, end)
	if err != nil {
		return out, fmt.Errorf("production: user report query: %w", err)
	}
	defer rs.Close()

	dayMap := map[string]*dayRow{}
	fileMap := map[string]*fileRow{}
	langMap := map[string]*languageRow{}
	toolMap := map[string]*toolRow{}
	for rs.Next() {
		var name, day, tool, ext, cmdClass, outcome, path string
		var linesAdd, linesDel int64
		if err := rs.Scan(&name, &day, &tool, &ext, &cmdClass, &outcome, &linesAdd, &linesDel, &path); err != nil {
			return out, fmt.Errorf("production: user report scan: %w", err)
		}
		if name != "" {
			out.UserName = name
		}
		if day == "" {
			day = from
		}
		d := dayMap[day]
		if d == nil {
			d = &dayRow{Date: day}
			dayMap[day] = d
		}
		t := toolMap[strings.ToLower(tool)]
		if t == nil {
			t = &toolRow{Tool: strings.ToLower(tool)}
			toolMap[strings.ToLower(tool)] = t
		}
		t.Calls++
		out.Totals.ToolCalls++
		if !isCodeFile(tool, ext, fileTools) {
			continue
		}
		d.LinesAdd += linesAdd
		d.LinesDel += linesDel
		d.Edits++
		if outcome == "error" {
			d.EditError++
		}
		if path != "" {
			f := fileMap[path]
			if f == nil {
				f = &fileRow{Path: path}
				fileMap[path] = f
			}
			f.Edits++
			f.LinesAdd += linesAdd
		}
		extKey := ext
		if extKey == "" {
			extKey = "(none)"
		}
		l := langMap[extKey]
		if l == nil {
			l = &languageRow{Ext: extKey}
			langMap[extKey] = l
		}
		l.Edits++
		l.LinesAdd += linesAdd
		t.Edits++
		t.LinesAdd += linesAdd
		out.Totals.EditCount++
		out.Totals.LinesAdd += linesAdd
		out.Totals.LinesDel += linesDel
		if outcome == "error" {
			out.Totals.EditErrors++
		}
	}
	out.Totals.UserKey = userKey
	out.Totals.NetLines = out.Totals.LinesAdd - out.Totals.LinesDel
	out.Totals.FailRate = rateOrNil(out.Totals.EditErrors, out.Totals.EditCount)
	out.Totals.RewriteRate = ratioOrNil(out.Totals.LinesDel, out.Totals.LinesAdd)
	out.Totals.VerifyDensity = ratioOrNil(out.Totals.VerifyRuns, out.Totals.EditCount)
	for _, d := range dayMap {
		out.Days = append(out.Days, *d)
	}
	sort.Slice(out.Days, func(i, j int) bool { return out.Days[i].Date < out.Days[j].Date })
	for _, f := range fileMap {
		out.Files = append(out.Files, *f)
	}
	sort.Slice(out.Files, func(i, j int) bool {
		if out.Files[i].Edits != out.Files[j].Edits {
			return out.Files[i].Edits > out.Files[j].Edits
		}
		return out.Files[i].LinesAdd > out.Files[j].LinesAdd
	})
	if len(out.Files) > 10 {
		out.Files = out.Files[:10]
	}
	for _, l := range langMap {
		out.Languages = append(out.Languages, *l)
	}
	sort.Slice(out.Languages, func(i, j int) bool { return out.Languages[i].LinesAdd > out.Languages[j].LinesAdd })
	if len(out.Languages) > 10 {
		out.Languages = out.Languages[:10]
	}
	for _, t := range toolMap {
		out.Tools = append(out.Tools, *t)
	}
	sort.Slice(out.Tools, func(i, j int) bool {
		if out.Tools[i].Calls != out.Tools[j].Calls {
			return out.Tools[i].Calls > out.Tools[j].Calls
		}
		return out.Tools[i].Tool < out.Tools[j].Tool
	})
	if len(out.Tools) > 12 {
		out.Tools = out.Tools[:12]
	}
	return out, nil
}

// usageByUser sums output tokens per member for the range.
func (s *Service) usageByUser(ctx context.Context, from, to string) (map[string]int64, error) {
	q := `SELECT user_key, SUM(output_tokens) FROM usage_daily WHERE date >= ? AND date <= ? GROUP BY user_key`
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
	if err != nil {
		return nil, fmt.Errorf("production: usage query: %w", err)
	}
	defer rs.Close()
	out := map[string]int64{}
	for rs.Next() {
		var key string
		var tokens int64
		if err := rs.Scan(&key, &tokens); err != nil {
			return nil, fmt.Errorf("production: usage scan: %w", err)
		}
		out[key] = tokens
	}
	return out, nil
}

// userName looks up the latest display name for a member key.
func (s *Service) userName(ctx context.Context, key string) string {
	var name string
	_ = s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT COALESCE(MAX(name), '') FROM users WHERE user_key = ?`), key).Scan(&name)
	return name
}

// settingsToolSet returns the custom file-tool names from settings.
func settingsToolSet(settings Settings) map[string]bool {
	out := map[string]bool{}
	for _, t := range settings.FileTools {
		out[strings.ToLower(t.Tool)] = true
	}
	return out
}

// isCodeFile reports whether the tool/ext pair counts as source-code output.
func isCodeFile(tool, ext string, files map[string]bool) bool {
	if !files[strings.ToLower(tool)] {
		return false
	}
	ext = strings.ToLower(strings.TrimPrefix(ext, "."))
	for _, doc := range DocExts {
		if ext == doc {
			return false
		}
	}
	return true
}

// rateOrNil returns num/den or nil for a zero denominator.
func rateOrNil(num, den int64) *float64 {
	if den <= 0 {
		return nil
	}
	v := float64(num) / float64(den)
	return &v
}

// ratioOrNil returns num/den or nil for a zero denominator.
func ratioOrNil(num, den int64) *float64 {
	if den <= 0 {
		return nil
	}
	v := float64(num) / float64(den)
	return &v
}
