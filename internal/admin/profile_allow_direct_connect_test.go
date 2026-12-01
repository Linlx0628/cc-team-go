package admin

import (
	"net/http"
	"testing"
)

// TestProfileAllowDirectConnectRoundTrip verifies the plan-level
// allowDirectConnect flag flows through every admin profile surface that the
// legacy settings page relied on: save/update, the settings document
// (profile list/detail view), share-code export/import and clone.
func TestProfileAllowDirectConnectRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	// 1. profile/save (JSON) sets the flag and its response view echoes it.
	resp, raw := env.postJSON("/api/profile/save", map[string]any{
		"profile":            "GLM",
		"allowDirectConnect": true,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	view, _ := decodeMap(t, raw)["profile"].(map[string]any)
	if view["allowDirectConnect"] != true {
		t.Fatalf("save view = %#v", view)
	}

	// 2. GET /api/settings exposes it per profile.
	_, raw = env.get("/api/settings")
	profiles, _ := decodeMap(t, raw)["profiles"].(map[string]any)
	glm, _ := profiles["GLM"].(map[string]any)
	if glm == nil || glm["allowDirectConnect"] != true {
		t.Fatalf("settings profile = %#v", glm)
	}

	// 3a. Export share code carries it; 3b. import creates a profile with it.
	resp, raw = env.get("/api/profile/export?profile=GLM")
	mustStatus(t, resp, http.StatusOK)
	code, _ := decodeMap(t, raw)["code"].(string)
	if code == "" {
		t.Fatalf("export code empty: %s", raw)
	}
	resp, raw = env.postJSON("/api/profile/import", map[string]any{
		"code": code, "name": "GLM2", "suffix": "glm2",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	_, raw = env.get("/api/settings")
	profiles, _ = decodeMap(t, raw)["profiles"].(map[string]any)
	glm2, _ := profiles["GLM2"].(map[string]any)
	if glm2 == nil || glm2["allowDirectConnect"] != true {
		t.Fatalf("imported profile = %#v", glm2)
	}

	// 4. Clone copies the flag.
	resp, raw = env.postJSON("/api/profile/clone", map[string]any{
		"profile": "GLM", "newName": "GLM3",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	clone, _ := decodeMap(t, raw)["profile"].(map[string]any)
	if clone == nil || clone["allowDirectConnect"] != true {
		t.Fatalf("clone profile = %#v", clone)
	}

	// 5. Explicit false clears it again.
	resp, raw = env.postJSON("/api/profile/save", map[string]any{
		"profile":            "GLM",
		"allowDirectConnect": false,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	view, _ = decodeMap(t, raw)["profile"].(map[string]any)
	if view["allowDirectConnect"] != false {
		t.Fatalf("cleared view = %#v", view)
	}
}
