package production

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// IngestMeta carries the request attribution for a batch of extracted events.
type IngestMeta struct {
	UserKey  string
	UserName string
	Profile  string
	Session  string
	Model    string
	// At is the request completion time; zero means "now".
	At time.Time
}

// Ingest persists extracted events: call events insert into tool_events
// (deduplicated on tool_id), result events backfill the matching call's
// outcome/error_kind (apply_patch children match through the "callid#n"
// prefix). It is a no-op when production tracking is disabled.
func (s *Service) Ingest(ctx context.Context, meta IngestMeta, events []Event) (int, error) {
	if len(events) == 0 {
		return 0, nil
	}
	settings, err := s.Settings(ctx)
	if err != nil {
		return 0, err
	}
	if !settings.Enabled {
		return 0, nil
	}
	at := meta.At
	if at.IsZero() {
		at = s.now()
	}
	ts := at.UTC().Format(time.RFC3339)
	affected := 0

	base := `INSERT INTO tool_events (time, user_key, user_name, profile, session, tool_id, tool,
		file_path, ext, lines_add, lines_del, outcome, error_kind, cmd_class, model)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	switch strings.ToLower(s.d.Name()) {
	case "mysql":
		base = strings.Replace(base, "INSERT INTO", "INSERT IGNORE INTO", 1)
	case "postgres", "sqlite":
		base += ` ON CONFLICT (tool_id) DO NOTHING`
	}
	stmt, err := s.db.PrepareContext(ctx, s.d.Rebind(base))
	if err != nil {
		return 0, fmt.Errorf("production: prepare insert: %w", err)
	}
	defer stmt.Close()

	for _, ev := range events {
		if ev.Result || ev.Tool == "" {
			continue
		}
		var filePath any
		if settings.StoreFilePaths && strings.TrimSpace(ev.FilePath) != "" {
			filePath = ev.FilePath
		}
		outcome := ev.Outcome
		if outcome == "" {
			outcome = "pending"
		}
		res, err := stmt.ExecContext(ctx, ts, meta.UserKey, nullString(meta.UserName), nullString(meta.Profile),
			nullString(meta.Session), ev.ToolID, ev.Tool, filePath, nullString(ev.Ext),
			ev.LinesAdd, ev.LinesDel, outcome, nullString(ev.ErrorKind), nullString(ev.CmdClass), nullString(meta.Model))
		if err != nil {
			return affected, fmt.Errorf("production: insert tool event: %w", err)
		}
		// INSERT ... ON CONFLICT DO NOTHING reports 0 affected rows for a
		// duplicate tool_id, which keeps Ingest idempotent across retries.
		if n, _ := res.RowsAffected(); n > 0 {
			affected += int(n)
		}
	}

	for _, ev := range events {
		if !ev.Result || strings.TrimSpace(ev.ToolID) == "" {
			continue
		}
		n, err := s.backfillResult(ctx, ev.ToolID, ev.Outcome, ev.ErrorKind)
		if err != nil {
			return affected, err
		}
		affected += n
	}
	return affected, nil
}

// backfillResult updates the outcome of pending call events.
func (s *Service) backfillResult(ctx context.Context, toolID, outcome, errKind string) (int, error) {
	if outcome == "" {
		outcome = "ok"
	}
	q := `UPDATE tool_events SET outcome = ?, error_kind = ? WHERE tool_id = ? AND outcome = 'pending'`
	res, err := s.db.ExecContext(ctx, s.d.Rebind(q), outcome, nullString(errKind), toolID)
	if err != nil {
		return 0, fmt.Errorf("production: backfill result: %w", err)
	}
	total := 0
	if n, _ := res.RowsAffected(); n > 0 {
		total = int(n)
	}
	if strings.Contains(toolID, "#") {
		return total, nil // apply_patch child ids are already specific
	}
	prefix := toolID + "#%"
	q = `UPDATE tool_events SET outcome = ?, error_kind = ? WHERE tool_id LIKE ? AND outcome = 'pending'`
	res, err = s.db.ExecContext(ctx, s.d.Rebind(q), outcome, nullString(errKind), prefix)
	if err != nil {
		return total, fmt.Errorf("production: backfill result prefix: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		total += int(n)
	}
	return total, nil
}

// filePredicate builds the SQL predicate for "file tool touching source code"
// and its arguments (legacy codeFileSql). Custom file tools from settings are
// included in the tool IN (...) list.
func (s *Service) filePredicate(settings Settings) (string, []any) {
	tools := append([]string{}, DefaultFileTools...)
	for _, t := range settings.FileTools {
		tools = append(tools, strings.ToLower(t.Tool))
	}
	files := make([]string, len(tools))
	args := make([]any, 0, len(tools)+len(DocExts))
	for i, t := range tools {
		files[i] = "?"
		args = append(args, t)
	}
	docs := make([]string, len(DocExts))
	for i, ext := range DocExts {
		docs[i] = "?"
		args = append(args, ext)
	}
	pred := "(tool IN (" + strings.Join(files, ",") + ") AND (ext IS NULL OR ext NOT IN (" + strings.Join(docs, ",") + ")))"
	return pred, args
}

// nullString turns an empty string into SQL NULL.
func nullString(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

var _ = sql.ErrNoRows
