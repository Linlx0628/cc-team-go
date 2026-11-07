package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	goldenKey     = "jx-SENTINELKEY-0001"
	goldenHost    = "gw.example.test:9443"
	goldenUser    = "测试成员甲"
	goldenCatalog = "{\n  \"models\": [\n    {\n      \"slug\": \"SENTINELSLUG\"\n    }\n  ]\n}"
	goldenModel   = "SENTINELSLUG"
)

// readGolden loads one legacy-generated installer from testdata.
func readGolden(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".txt"))
	if err != nil {
		t.Fatalf("read golden %s: %v", name, err)
	}
	return string(raw)
}

// TestBuildersMatchLegacyGolden pins every builder byte-for-byte against output
// captured from the legacy Node generators (lib/claude-setup-script.mjs and
// lib/codex-setup-script.mjs).
func TestBuildersMatchLegacyGolden(t *testing.T) {
	cases := []struct {
		name string
		got  func() string
	}{
		{"claude-sh-http-nobase", func() string {
			return BuildClaudeScript(goldenKey, goldenHost, goldenUser, "http", "")
		}},
		{"claude-sh-https-base", func() string {
			return BuildClaudeScript(goldenKey, goldenHost, goldenUser, "https", "/team1")
		}},
		{"claude-sh-emptypath", func() string {
			return BuildClaudeScript(goldenKey, goldenHost, goldenUser, "", "")
		}},
		{"claude-win-http-nobase", func() string {
			return BuildClaudeScriptWin(goldenKey, goldenHost, goldenUser, "http", "")
		}},
		{"claude-win-https-base", func() string {
			return BuildClaudeScriptWin(goldenKey, goldenHost, goldenUser, "https", "/team1")
		}},
		{"codex-sh-empty", func() string {
			return BuildCodexScript(goldenKey, goldenHost, goldenUser, "http", "")
		}},
		{"codex-win-empty", func() string {
			return BuildCodexScriptWin(goldenKey, goldenHost, goldenUser, "http", "")
		}},
		{"codex-sh-http", func() string {
			return BuildCodexScriptWithCatalog(goldenKey, goldenHost, goldenUser, "http", "", goldenCatalog, goldenModel)
		}},
		{"codex-sh-nomodel", func() string {
			return BuildCodexScriptWithCatalog(goldenKey, goldenHost, goldenUser, "https", "", goldenCatalog, "")
		}},
		{"codex-win-http", func() string {
			return BuildCodexScriptWinWithCatalog(goldenKey, goldenHost, goldenUser, "http", "", goldenCatalog, goldenModel)
		}},
		{"codex-win-nomodel", func() string {
			return BuildCodexScriptWinWithCatalog(goldenKey, goldenHost, goldenUser, "https", "", goldenCatalog, "")
		}},
	}
	for _, tc := range cases {
		got := tc.got()
		want := readGolden(t, tc.name)
		if got == want {
			continue
		}
		t.Errorf("%s diverges from the legacy generator", tc.name)
		reportFirstDiff(t, want, got)
	}
}

// reportFirstDiff prints the first differing line so a regression is easy to
// locate without dumping two multi-kilobyte scripts.
func reportFirstDiff(t *testing.T, want, got string) {
	t.Helper()
	wantLines := strings.Split(want, "\n")
	gotLines := strings.Split(got, "\n")
	for i := 0; i < len(wantLines) || i < len(gotLines); i++ {
		var wantLine, gotLine string
		if i < len(wantLines) {
			wantLine = wantLines[i]
		}
		if i < len(gotLines) {
			gotLine = gotLines[i]
		}
		if wantLine != gotLine {
			t.Errorf("first diff at line %d:\n legacy: %q\n    got: %q", i+1, wantLine, gotLine)
			return
		}
	}
	t.Errorf("outputs differ only in trailing section (len want=%d got=%d)", len(want), len(got))
}

// TestClaudeScriptSubstitutions asserts the member-specific values and the
// documented Claude Code behaviours land in the generated installers.
func TestClaudeScriptSubstitutions(t *testing.T) {
	sh := BuildClaudeScript(goldenKey, goldenHost, goldenUser, "https", "/team1")
	win := BuildClaudeScriptWin(goldenKey, goldenHost, goldenUser, "https", "/team1")

	baseURL := "https://gw.example.test:9443/team1"
	originURL := "https://gw.example.test:9443"
	for name, text := range map[string]string{"sh": sh, "win": win} {
		mustContain(t, name+" base url", text, baseURL)
		mustContain(t, name+" key", text, goldenKey)
		mustContain(t, name+" username", text, goldenUser)
		mustContain(t, name+" token env", text, "ANTHROPIC_AUTH_TOKEN")
		mustContain(t, name+" base env", text, "ANTHROPIC_BASE_URL")
		mustContain(t, name+" config dir", text, "CLAUDE_CONFIG_DIR")
		mustContain(t, name+" backup name", text, "settings.json.backup-ccteam-")
		mustContain(t, name+" backup marker", text, ".backup-ccteam-")
		mustNotContain(t, name+" placeholder", text, "__CC_")
	}
	// The suffix only ever applies to the Anthropic base URL; the connectivity
	// probe keeps hitting the origin so a broken suffix cannot mask itself.
	mustContain(t, "sh origin probe", sh, originURL)
	if strings.Contains(strings.SplitN(sh, "URL_VALUE=", 2)[0], "/team1") {
		t.Errorf("base path leaked into the prelude of the sh installer")
	}
	mustContain(t, "win json depth", win, "ConvertTo-Json -Depth 100")
	mustContain(t, "sh json depth guard", sh, "ANTHROPIC_BASE_URL")

	// No suffix: the Claude installer must use the bare origin.
	plain := BuildClaudeScript(goldenKey, goldenHost, goldenUser, "http", "")
	mustContain(t, "plain base url", plain, `URL_VALUE="http://gw.example.test:9443"`)
	if strings.Contains(plain, `URL_VALUE="http://gw.example.test:9443/`) {
		t.Errorf("empty basePath produced a trailing slash")
	}

	// Empty proto defaults to http (legacy `proto || "http"`).
	if got, want := BuildClaudeScript(goldenKey, goldenHost, goldenUser, "", ""), readGolden(t, "claude-sh-http-nobase"); got != want {
		t.Errorf("empty proto did not default to http")
	}
	if got, want := BuildClaudeScriptWin(goldenKey, goldenHost, goldenUser, "", ""), readGolden(t, "claude-win-http-nobase"); got != want {
		t.Errorf("empty proto did not default to http for PowerShell")
	}
}

// TestCodexScriptSubstitutions asserts the Codex installer's provider block,
// wire protocol and catalog plumbing.
func TestCodexScriptSubstitutions(t *testing.T) {
	sh := BuildCodexScriptWithCatalog(goldenKey, goldenHost, goldenUser, "https", "", goldenCatalog, goldenModel)
	win := BuildCodexScriptWinWithCatalog(goldenKey, goldenHost, goldenUser, "https", "", goldenCatalog, goldenModel)

	for name, text := range map[string]string{"sh": sh, "win": win} {
		mustContain(t, name+" provider section", text, "[model_providers.ccteam]")
		mustContain(t, name+" wire api", text, `wire_api = "responses"`)
		mustContain(t, name+" provider base", text, `base_url = "https://gw.example.test:9443/v1"`)
		mustContain(t, name+" openai base", text, `openai_base_url = "https://gw.example.test:9443/v1"`)
		mustContain(t, name+" catalog key", text, `model_catalog_json = "~/.codex/models.json"`)
		mustContain(t, name+" default model", text, `model = "SENTINELSLUG"`)
		mustContain(t, name+" catalog body", text, `"slug": "SENTINELSLUG"`)
		mustContain(t, name+" key", text, goldenKey)
		mustContain(t, name+" username", text, goldenUser)
		mustContain(t, name+" config backup", text, "config.toml.backup-ccteam-")
		mustContain(t, name+" models backup", text, "models.json.backup-ccteam-")
		mustNotContain(t, name+" placeholder", text, "__CC_")
		mustNotContain(t, name+" stray base path", text, "/team1")
	}
	mustContain(t, "sh model note", sh, "（默认模型 SENTINELSLUG）")
	mustContain(t, "sh model tail", sh, "默认模型 SENTINELSLUG；模型选择器中可切换方案配置的其他别名。")
	mustContain(t, "win model tail", win, "Write-Host \"默认模型 SENTINELSLUG；模型选择器中可切换方案配置的其他别名。\"")

	// Without a default model the two "默认模型" mentions disappear entirely,
	// exactly like the legacy conditional.
	for name, text := range map[string]string{
		"sh":  BuildCodexScriptWithCatalog(goldenKey, goldenHost, goldenUser, "https", "", goldenCatalog, ""),
		"win": BuildCodexScriptWinWithCatalog(goldenKey, goldenHost, goldenUser, "https", "", goldenCatalog, ""),
	} {
		mustNotContain(t, name+" note", text, "默认模型")
		mustNotContain(t, name+" model key", text, `model = "`)
		mustNotContain(t, name+" placeholder", text, "__CC_")
		mustContain(t, name+" provider section", text, "[model_providers.ccteam]")
	}

	// The mandated builders ship the empty catalog rather than a broken one.
	for name, text := range map[string]string{
		"sh":  BuildCodexScript(goldenKey, goldenHost, goldenUser, "http", "/ignored"),
		"win": BuildCodexScriptWin(goldenKey, goldenHost, goldenUser, "http", "/ignored"),
	} {
		mustContain(t, name+" empty catalog", text, `"models": []`)
		mustNotContain(t, name+" placeholder", text, "__CC_")
		mustContain(t, name+" provider base", text, `base_url = "http://gw.example.test:9443/v1"`)
	}
}

// TestEmptyCatalogJSONIsValid documents the shape handed to members without any
// Responses alias.
func TestEmptyCatalogJSONIsValid(t *testing.T) {
	if EmptyCodexCatalogJSON != "{\n  \"models\": []\n}" {
		t.Fatalf("EmptyCodexCatalogJSON = %q", EmptyCodexCatalogJSON)
	}
	if got := codexCatalogJSON(nil); got != EmptyCodexCatalogJSON {
		t.Errorf("codexCatalogJSON(nil) = %q", got)
	}
}

func mustContain(t *testing.T, label, text, want string) {
	t.Helper()
	if !strings.Contains(text, want) {
		t.Errorf("%s: output does not contain %q", label, want)
	}
}

func mustNotContain(t *testing.T, label, text, unwanted string) {
	t.Helper()
	if strings.Contains(text, unwanted) {
		t.Errorf("%s: output unexpectedly contains %q", label, unwanted)
	}
}
