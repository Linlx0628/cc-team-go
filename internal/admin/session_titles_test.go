package admin

import (
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSessionTitlesClaude(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CC_CLAUDE_PROJECTS_DIR", root)
	t.Setenv("CC_CODEX_DIR", filepath.Join(t.TempDir(), "none"))
	id := "11111111-2222-3333-4444-555555555555"
	writeFile(t, filepath.Join(root, "proj", id+".jsonl"),
		`{"type":"user","message":"old"}`+"\n"+
			`{"type":"ai-title","aiTitle":"第一个标题"}`+"\n"+
			`{"type":"ai-title","aiTitle":"最终标题"}`+"\n")

	titles := newSessionTitles(nil)
	got := titles.Lookup([]string{"hdr:" + id, "pck:" + id, "dig:x", "nosession"})
	if got["hdr:"+id] != "最终标题" {
		t.Fatalf("hdr title = %q", got["hdr:"+id])
	}
	if _, ok := got["pck:"+id]; ok {
		t.Fatalf("Claude uuid should not be resolved from pck: %v", got)
	}
	if _, ok := got["dig:x"]; ok {
		t.Fatal("dig: must not be looked up")
	}
	if len(got) != 1 {
		t.Fatalf("unexpected titles: %v", got)
	}

	// 第二次命中缓存，同时未知 id 不入表。
	got2 := titles.Lookup([]string{"hdr:" + id, "hdr:00000000-0000-0000-0000-000000000000"})
	if got2["hdr:"+id] != "最终标题" || len(got2) != 1 {
		t.Fatalf("cache lookup = %v", got2)
	}
}

func TestSessionTitlesCodex(t *testing.T) {
	claudeRoot := filepath.Join(t.TempDir(), "none")
	codexRoot := t.TempDir()
	t.Setenv("CC_CLAUDE_PROJECTS_DIR", claudeRoot)
	t.Setenv("CC_CODEX_DIR", codexRoot)
	id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	name := "rollout-2026-01-01T00-00-00-" + id + ".jsonl"
	writeFile(t, filepath.Join(codexRoot, "sessions", "2026", "01", "01", name),
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions\n注入内容"}]}}`+"\n"+
			`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"帮我重构  网关性能"}]}}`+"\n")

	titles := newSessionTitles(nil)
	got := titles.Lookup([]string{"hdr:" + id, "pck:" + id})
	if got["hdr:"+id] != "帮我重构 网关性能" {
		t.Fatalf("hdr title = %q", got["hdr:"+id])
	}
	if got["pck:"+id] != "帮我重构 网关性能" {
		t.Fatalf("pck title = %q", got["pck:"+id])
	}
}

func TestSessionTitlesDisabledWhenDirsMissing(t *testing.T) {
	t.Setenv("CC_CLAUDE_PROJECTS_DIR", filepath.Join(t.TempDir(), "none1"))
	t.Setenv("CC_CODEX_DIR", filepath.Join(t.TempDir(), "none2"))
	titles := newSessionTitles(nil)
	if got := titles.Lookup([]string{"hdr:abc"}); len(got) != 0 {
		t.Fatalf("expected empty, got %v", got)
	}
}
