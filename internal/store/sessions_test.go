package store

// sessions_test.go —— 会话查询的 SQL 契约（聚合口径、NULL 处理、范围过滤）。

import (
	"context"
	"testing"
)

func TestSessionUsageRowsAggregatesProfiles(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	mustExec(t, db, `INSERT INTO usage_session (profile,user_key,session,date,first_seen,last_seen,input_tokens,output_tokens,requests,cache_creation,cache_read,client)
		VALUES ('glm','u1','s1','2026-11-05','2026-11-05T01:00:00Z','2026-11-05T02:00:00Z',100,10,2,5,50,'zeta')`)
	mustExec(t, db, `INSERT INTO usage_session (profile,user_key,session,date,first_seen,last_seen,input_tokens,output_tokens,requests,cache_creation,cache_read,client)
		VALUES ('kimi','u1','s1','2026-11-06','2026-11-06T01:00:00Z','2026-11-06T03:00:00Z',200,20,3,7,60,'alpha')`)
	mustExec(t, db, `INSERT INTO usage_session (profile,user_key,session,date,first_seen,last_seen,input_tokens,output_tokens,requests,cache_creation,cache_read,client)
		VALUES ('glm','u2','s1','2026-11-06','2026-11-06T01:00:00Z','2026-11-06T02:00:00Z',5,1,1,0,0,NULL)`)

	rows, err := s.SessionUsageRows(ctx, SessionScope{From: "2026-11-05", To: "2026-11-06"})
	if err != nil {
		t.Fatalf("SessionUsageRows: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2 (u1 folded, u2)", len(rows))
	}
	for _, r := range rows {
		if r.UserKey != "u1" {
			continue
		}
		if r.Input != 300 || r.Output != 30 || r.Requests != 5 {
			t.Fatalf("u1 sums = %+v", r)
		}
		if r.CacheCreation != 12 || r.CacheRead != 110 || r.Days != 2 {
			t.Fatalf("u1 cache/days = %+v", r)
		}
		if !r.HasClient || r.Client != "alpha" {
			t.Fatalf("u1 client = %+v, want MIN(client)=alpha", r)
		}
		if r.FirstSeen != "2026-11-05T01:00:00Z" || r.LastSeen != "2026-11-06T03:00:00Z" {
			t.Fatalf("u1 times = %q..%q", r.FirstSeen, r.LastSeen)
		}
	}
	for _, r := range rows {
		if r.UserKey == "u2" && r.HasClient {
			t.Fatalf("NULL client should stay unset: %+v", r)
		}
	}

	// 用户过滤。
	rows, err = s.SessionUsageRows(ctx, SessionScope{From: "2026-11-05", To: "2026-11-06", UserKeys: []string{"u2"}})
	if err != nil {
		t.Fatalf("SessionUsageRows user filter: %v", err)
	}
	if len(rows) != 1 || rows[0].UserKey != "u2" {
		t.Fatalf("user filter rows = %+v", rows)
	}

	// profile 过滤（含 1=0 语义）。
	rows, err = s.SessionUsageRows(ctx, SessionScope{From: "2026-11-05", To: "2026-11-06", ProfileWhere: "1=0"})
	if err != nil {
		t.Fatalf("SessionUsageRows profile filter: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("1=0 rows = %+v", rows)
	}
}

func TestSessionToolStatsAndFiles(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	seed := func(id, at, user, session, tool, path, ext string, add, del int64, outcome string) {
		t.Helper()
		mustExec(t, db, `INSERT INTO tool_events (time,user_key,user_name,profile,session,tool_id,tool,file_path,ext,lines_add,lines_del,outcome)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, at, user, "U", "glm", session, id, tool, path, ext, add, del, outcome)
	}
	seed("c1", "2026-11-05T02:00:00Z", "u1", "s1", "edit", "/work/demo/a.go", "go", 10, 2, "ok")
	seed("c2", "2026-11-05T02:05:00Z", "u1", "s1", "write", "/work/demo/b.md", "md", 5, 0, "ok")
	seed("c3", "2026-11-05T02:06:00Z", "u1", "s1", "bash", "", "", 0, 0, "error")
	seed("c4", "2026-11-05T02:07:00Z", "u1", "", "edit", "/work/demo/c.go", "go", 3, 1, "ok")
	seed("c5", "2026-11-04T10:00:00Z", "u1", "s1", "edit", "/work/old/d.go", "go", 99, 0, "ok")

	scope := SessionScope{
		From: "2026-11-05", To: "2026-11-05",
		FileTools: []string{"edit", "write"},
		DocExts:   []string{"md"},
	}
	stats, err := s.SessionToolStats(ctx, scope)
	if err != nil {
		t.Fatalf("SessionToolStats: %v", err)
	}
	if len(stats) != 2 {
		t.Fatalf("stats rows = %d, want 2 (s1 + empty session)", len(stats))
	}
	bySession := map[string]SessionToolStat{}
	for _, st := range stats {
		bySession[st.Session] = st
	}
	s1 := bySession["s1"]
	if s1.ToolCalls != 3 || s1.Edits != 1 || s1.LinesAdd != 10 || s1.LinesDel != 2 || s1.Files != 1 || s1.Errors != 1 {
		t.Fatalf("s1 stats = %+v", s1)
	}
	if s1.FirstTime != "2026-11-05T02:00:00Z" || s1.LastTime != "2026-11-05T02:06:00Z" {
		t.Fatalf("s1 times = %q..%q", s1.FirstTime, s1.LastTime)
	}
	if empty := bySession[""]; empty.ToolCalls != 1 || empty.Edits != 1 {
		t.Fatalf("empty session stats = %+v", empty)
	}

	files, err := s.SessionFileRows(ctx, scope)
	if err != nil {
		t.Fatalf("SessionFileRows: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("file rows = %+v, want 2", files)
	}
	for _, f := range files {
		if f.Path == "/work/demo/b.md" {
			t.Fatalf("doc extension must be excluded: %+v", f)
		}
	}
}

func TestUsageTotalsByUser(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	mustExec(t, db, `INSERT INTO usage_daily (profile,date,user_key,input_tokens,output_tokens,requests,cache_creation,cache_read)
		VALUES ('glm','2026-11-05','u1',100,20,2,0,10)`)
	mustExec(t, db, `INSERT INTO usage_daily (profile,date,user_key,input_tokens,output_tokens,requests,cache_creation,cache_read)
		VALUES ('kimi','2026-11-06','u1',50,5,1,0,0)`)
	mustExec(t, db, `INSERT INTO usage_daily (profile,date,user_key,input_tokens,output_tokens,requests,cache_creation,cache_read)
		VALUES ('glm','2026-11-06','u2',7,3,1,0,0)`)

	rows, err := s.UsageTotalsByUser(ctx, SessionScope{From: "2026-11-05", To: "2026-11-06"})
	if err != nil {
		t.Fatalf("UsageTotalsByUser: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("totals rows = %+v", rows)
	}
	if rows[0].UserKey != "u1" || rows[0].Tokens != 175 || rows[0].Requests != 3 {
		t.Fatalf("u1 totals = %+v", rows[0])
	}
	if rows[1].UserKey != "u2" || rows[1].Tokens != 10 || rows[1].Requests != 1 {
		t.Fatalf("u2 totals = %+v", rows[1])
	}

	rows, err = s.UsageTotalsByUser(ctx, SessionScope{From: "2026-11-05", To: "2026-11-06", UserKeys: []string{"u2"}})
	if err != nil {
		t.Fatalf("UsageTotalsByUser user filter: %v", err)
	}
	if len(rows) != 1 || rows[0].UserKey != "u2" {
		t.Fatalf("filtered totals = %+v", rows)
	}
}
