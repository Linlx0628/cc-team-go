package admin

import (
	"net/http"
	"strings"
	"testing"
)

func TestReportSettingsValidation(t *testing.T) {
	e := newReviewTestEnv(t)
	csrf := e.login()
	res, body := e.get("/api/report-settings")
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "weeklyDay") {
		t.Fatalf("get settings: %d %s", res.StatusCode, body)
	}
	res, body = e.postJSON("/api/report-settings", map[string]any{
		"enabled": true, "weeklyDay": 9, "weeklyHour": 9, "monthlyDay": 1,
	}, csrf)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid weekday should 400: %d %s", res.StatusCode, body)
	}
	res, body = e.postJSON("/api/report-settings", map[string]any{
		"enabled": true, "weeklyDay": 1, "weeklyHour": 9, "monthlyDay": 1,
	}, csrf)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("save settings: %d %s", res.StatusCode, body)
	}
	res, body = e.postJSON("/api/reports/run?kind=nope", map[string]any{}, csrf)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid kind should 400: %d %s", res.StatusCode, body)
	}
}
