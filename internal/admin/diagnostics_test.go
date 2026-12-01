package admin

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"cc-team-go/internal/config"
)

func TestDiagnosticsBundleRedaction(t *testing.T) {
	env := newTestEnv(t)
	env.login()
	if err := env.cfg.Update(context.Background(), func(c *config.Config) error {
		p := c.Profiles["GLM"]
		p.Users = map[string]*config.ProfileUser{
			"jx-diagnostics-test-key": {Key: "real-upstream-credential"},
		}
		c.Profiles["GLM"] = p
		return nil
	}); err != nil {
		t.Fatalf("update config: %v", err)
	}

	resp, raw := env.get("/api/diagnostics")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostics status = %d body=%s", resp.StatusCode, raw)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/zip") {
		t.Fatalf("content-type = %q, want zip", ct)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	files := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read %s: %v", f.Name, err)
		}
		files[f.Name] = data
	}
	for _, name := range []string{"meta.json", "config.json", "checks.json", "errors.json", "audit.json", "metrics.json", "problems.json"} {
		if files[name] == nil {
			t.Fatalf("missing %s in bundle (have %v)", name, diagKeys(files))
		}
	}
	joined := string(bytes.Join(diagValues(files), []byte("\n")))
	for _, secret := range []string{"sk-real", "user:secret", "jx-test", "s3cret", "jx-diagnostics-test-key", "real-upstream-credential"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("bundle leaks secret %q", secret)
		}
	}
	var meta map[string]any
	if err := json.Unmarshal(files["meta.json"], &meta); err != nil {
		t.Fatalf("meta.json: %v", err)
	}
	if meta["version"] == "" {
		t.Fatalf("meta.version empty: %v", meta)
	}
	var checks map[string]any
	if err := json.Unmarshal(files["checks.json"], &checks); err != nil {
		t.Fatalf("checks.json: %v", err)
	}
	if _, ok := checks["db"]; !ok {
		t.Fatalf("checks.db missing: %v", checks)
	}
	var problems []any
	if err := json.Unmarshal(files["problems.json"], &problems); err != nil {
		t.Fatalf("problems.json: %v", err)
	}
	if len(problems) > 0 {
		t.Fatalf("diagnostics problems: %v", problems)
	}
}

func diagKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func diagValues(m map[string][]byte) [][]byte {
	out := make([][]byte, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}
