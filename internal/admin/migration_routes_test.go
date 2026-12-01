package admin

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLegacyMigrationAnalyzeAndGuards(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	src := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", src)
	if err != nil {
		t.Fatalf("open source: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE users (
		profile TEXT NOT NULL, user_key TEXT NOT NULL, name TEXT NOT NULL,
		total_input INTEGER DEFAULT 0, total_output INTEGER DEFAULT 0,
		total_requests INTEGER DEFAULT 0, cache_creation INTEGER DEFAULT 0,
		cache_read INTEGER DEFAULT 0, last_active TEXT,
		PRIMARY KEY (profile, user_key))`); err != nil {
		t.Fatalf("create users: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO users(profile, user_key, name, total_requests) VALUES ('GLM','jx-legacy','旧成员',3)`); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close source: %v", err)
	}

	body, contentType := legacyMultipart(t, src, "")
	resp, raw := env.request(http.MethodPost, "/api/migrations/legacy/analyze", body, contentType, csrf)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("analyze status=%d body=%s", resp.StatusCode, raw)
	}
	var out migrationReportJSON
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode analyze: %v", err)
	}
	if out.Mode != "preview" || out.SourceName != "legacy.db" {
		t.Fatalf("unexpected preview report: %+v", out)
	}
	if len(out.Tables) == 0 || out.Tables[0].Table != "users" || out.Tables[0].Source != 1 {
		t.Fatalf("users count not reported first: %+v", out.Tables[:1])
	}
	preservedListen := env.srv.cfg.Current().Server.Listen
	preservedPassword := env.srv.cfg.Current().DashboardPassword
	if out.Driver != "sqlite" {
		t.Fatalf("driver=%q", out.Driver)
	}

	// Invalid file: an upload that is not a SQLite database must be rejected.
	bad := bytes.NewBufferString("not a database at all")
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	part, _ := mw.CreateFormFile("file", "data.db")
	_, _ = part.Write(bad.Bytes())
	_ = mw.Close()
	resp, raw = env.request(http.MethodPost, "/api/migrations/legacy/analyze", mp.Bytes(), mw.FormDataContentType(), csrf)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "migration_invalid_sqlite") {
		t.Fatalf("invalid sqlite status=%d body=%s", resp.StatusCode, raw)
	}

	// Import must require the typed confirmation before touching the target.
	body, contentType = legacyMultipart(t, src, "")
	resp, raw = env.request(http.MethodPost, "/api/migrations/legacy/import", body, contentType, csrf)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "migration_confirm_required") {
		t.Fatalf("import without confirm status=%d body=%s", resp.StatusCode, raw)
	}

	// Full import: copy users + apply the legacy config.json.
	body, contentType = legacyMultipartFields(t, src, "legacy-pass", map[string]string{
		"confirm":         "MIGRATE",
		"backupConfirmed": "1",
	})
	resp, raw = env.request(http.MethodPost, "/api/migrations/legacy/import", body, contentType, csrf)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import status=%d body=%s", resp.StatusCode, raw)
	}
	var imported migrationReportJSON
	if err := json.Unmarshal(raw, &imported); err != nil {
		t.Fatalf("decode import: %v", err)
	}
	if imported.Mode != "import" || imported.TotalWrite < 1 || !imported.ConfigApplied {
		t.Fatalf("unexpected import result: %+v", imported)
	}
	if pair := imported.Verify["users"]; len(pair) != 2 || pair[0] != 1 || pair[1] != 1 {
		t.Fatalf("verify users = %v", pair)
	}
	if got := env.srv.cfg.Current().DashboardPassword; got != preservedPassword {
		t.Fatalf("legacy config overwrote admin password: %q -> %q", preservedPassword, got)
	}
	if got := env.srv.cfg.Current().Server.Listen; got != preservedListen {
		t.Fatalf("legacy config overwrote server.listen: %q -> %q", preservedListen, got)
	}
	if got := env.srv.cfg.Current().Database.Driver; got != "sqlite" {
		t.Fatalf("legacy config overwrote database driver: %q", got)
	}
}

func legacyMultipartFields(t *testing.T, src, cfgPassword string, fields map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for key, value := range fields {
		_ = mw.WriteField(key, value)
	}
	part, err := mw.CreateFormFile("file", "legacy.db")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	data, err := readFileBytes(src)
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	_, _ = part.Write(data)
	cfgPart, _ := mw.CreateFormFile("config", "config.json")
	_, _ = cfgPart.Write([]byte(`{"dashboardPassword":"` + cfgPassword + `"}`))
	_ = mw.Close()
	return buf.Bytes(), mw.FormDataContentType()
}

func readFileBytes(path string) ([]byte, error) { return os.ReadFile(path) }

func legacyMultipart(t *testing.T, src, configPath string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "legacy.db")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	data, err := readFileBytes(src)
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatalf("write source: %v", err)
	}
	if configPath != "" {
		cfgPart, _ := mw.CreateFormFile("config", "config.json")
		_, _ = cfgPart.Write([]byte(`{"dashboardPassword":"legacy-pass"}`))
	}
	_ = mw.Close()
	return buf.Bytes(), mw.FormDataContentType()
}

func TestLegacyConfigOnlyImport(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("config", "config.json")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	_, _ = part.Write([]byte(`{"dashboardPassword":"legacy-only-pass","profiles":{"GLM":{"suffix":"glm","name":"GLM","protocol":"anthropic","upstream":"https://example.invalid"}}}`))
	_ = mw.Close()

	resp, raw := env.request(http.MethodPost, "/api/migrations/legacy/config", buf.Bytes(), mw.FormDataContentType(), csrf)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config import status=%d body=%s", resp.StatusCode, raw)
	}
	var out struct {
		Applied  bool   `json:"applied"`
		Profiles int    `json:"profiles"`
		Users    int    `json:"users"`
		Path     string `json:"configPath"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.Applied || out.Profiles == 0 || out.Path == "" {
		t.Fatalf("unexpected result: %+v", out)
	}
	cur := env.srv.cfg.Current()
	if _, ok := cur.Profiles["GLM"]; !ok {
		t.Fatalf("profile not imported: %+v", cur.Profiles)
	}
	if cur.DashboardPassword == "legacy-only-pass" {
		t.Fatalf("legacy dashboard password must not overwrite current admin password")
	}
}
