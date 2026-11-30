package production

// session_labels_test.go —— 会话级项目归属（旧版 clusterSessions 口径）。

import "testing"

func labelsOf(edits []SessionFileEdit) SessionProject {
	return SessionProjectLabels(edits)[SessionProjectKey("u", "s")]
}

func TestSessionProjectSingleFile(t *testing.T) {
	// 相对路径取首段。
	got := labelsOf([]SessionFileEdit{{UserKey: "u", Session: "s", Path: "demo/src/a.go", LinesAdd: 10, LinesDel: 2}})
	if got.Label != "demo" || got.Cross != 0 || got.Weight != 12 {
		t.Fatalf("relative single file = %+v", got)
	}
	// 绝对路径取仓库名（/Users/<name> 会被剥掉）。
	got = labelsOf([]SessionFileEdit{{UserKey: "u", Session: "s", Path: "/Users/dev/demo/src/a.go", LinesAdd: 3, LinesDel: 1}})
	if got.Label != "demo" || got.Cross != 0 || got.Weight != 4 {
		t.Fatalf("absolute single file = %+v", got)
	}
	// 噪音目录落到「(本地配置)」。
	got = labelsOf([]SessionFileEdit{{UserKey: "u", Session: "s", Path: "/Users/dev/.claude/settings.json", LinesAdd: 1}})
	if got.Label != localConfigLabel {
		t.Fatalf("noise single file = %+v", got)
	}
}

func TestSessionProjectMultiFile(t *testing.T) {
	// 两个项目 12 : 10，谁都不到 60% → 两簇，主项目取最重。
	got := labelsOf([]SessionFileEdit{
		{UserKey: "u", Session: "s", Path: "/Users/dev/demo/src/a.go", LinesAdd: 10, LinesDel: 2},
		{UserKey: "u", Session: "s", Path: "/Users/dev/demo2/src/b.py", LinesAdd: 7, LinesDel: 3},
	})
	if got.Label != "demo" || got.Cross != 1 || got.Weight != 22 {
		t.Fatalf("split projects = %+v", got)
	}
	if len(got.Labels) != 2 || got.Labels[0] != "demo" || got.Labels[1] != "demo2" {
		t.Fatalf("labels = %v", got.Labels)
	}

	// 90% 集中在一个项目 → 整个会话归它。
	got = labelsOf([]SessionFileEdit{
		{UserKey: "u", Session: "s", Path: "/Users/dev/demo/a.go", LinesAdd: 90},
		{UserKey: "u", Session: "s", Path: "/Users/dev/other/b.py", LinesAdd: 10},
	})
	if got.Label != "demo" || got.Cross != 0 || len(got.Labels) != 1 {
		t.Fatalf("dominant project = %+v", got)
	}
}

func TestSessionProjectLocalBucket(t *testing.T) {
	// 根级散文件 + 一个子项目：本地桶按权重参与排序。
	got := labelsOf([]SessionFileEdit{
		{UserKey: "u", Session: "s", Path: "/Users/dev/scripts.sh", LinesAdd: 10},
		{UserKey: "u", Session: "s", Path: "/Users/dev/demo/a.go", LinesAdd: 5},
	})
	if got.Label != localConfigLabel || got.Cross != 1 {
		t.Fatalf("local bucket = %+v", got)
	}
	if len(got.Labels) != 2 || got.Labels[1] != "demo" {
		t.Fatalf("local labels = %v", got.Labels)
	}
}

func TestSessionProjectKeysAreIndependent(t *testing.T) {
	all := SessionProjectLabels([]SessionFileEdit{
		{UserKey: "u1", Session: "s", Path: "/Users/dev/demo/a.go", LinesAdd: 1},
		{UserKey: "u2", Session: "s", Path: "/Users/dev/other/b.go", LinesAdd: 1},
	})
	if len(all) != 2 {
		t.Fatalf("keys = %d, want 2", len(all))
	}
	if all[SessionProjectKey("u1", "s")].Label != "demo" || all[SessionProjectKey("u2", "s")].Label != "other" {
		t.Fatalf("unexpected labels: %+v", all)
	}
}
