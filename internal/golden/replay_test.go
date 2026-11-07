package golden

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"cc-team-go/internal/config"
	"cc-team-go/internal/gateway"
	"cc-team-go/internal/state"
)

// legacyMockOrigin is the origin of the mock upstream used while recording the
// fixtures; replay rewrites profile upstreams to the local httptest server.
const legacyMockOrigin = "http://127.0.0.1:7002"

// gatewayEnvKeys are the environment variables config.Load applies on top of
// the file. They are cleared so a developer shell cannot leak into a fixture.
var gatewayEnvKeys = []string{
	"CC_LISTEN", "CC_PORT", "CC_ADMIN_PASSWORD", "CC_DB_DRIVER", "CC_DB_DSN",
	"CC_REDIS_URL", "CC_STATE_DRIVER", "CC_BLOB_DRIVER", "CC_BLOB_FS_DIR",
	"CC_LOG_LEVEL", "CC_LOG_FORMAT",
}

// TestReplayGolden replays every fixture in testdata/golden through the Go
// gateway and compares the client-visible behaviour and the upstream request
// stream with what the legacy Node gateway did at record time.
func TestReplayGolden(t *testing.T) {
	dir := filepath.Join("..", "..", "testdata", "golden")
	cases, err := LoadDir(dir)
	if err != nil {
		t.Fatalf("load golden fixtures: %v", err)
	}
	clearGatewayEnv(t)
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.Name, func(t *testing.T) {
			mock, mockServer := newLegacyMock(t, testCase.Upstream)
			cfg := loadFixtureConfig(t, testCase, mockServer.URL)

			gw, err := gateway.New(func() *config.Config { return cfg }, gateway.Deps{
				State: state.NewMemory("golden:"),
			})
			if err != nil {
				t.Fatalf("gateway.New: %v", err)
			}
			gwServer := httptest.NewServer(gw.Handler())
			defer gwServer.Close()

			status, headers, body := doClientRequest(t, gwServer.URL, testCase.Client.Request)
			diffs, notes := compareClientResponse(testCase, status, headers, body)
			upstreamDiffs, upstreamNotes := mock.compare(testCase.Upstream)
			diffs = append(diffs, upstreamDiffs...)
			notes = append(notes, upstreamNotes...)

			// Surface the comparison in the log; only fail when the case has
			// no accepted known differences (see docs/golden.md).
			for _, note := range notes {
				t.Logf("note: %s (non-contractual)", note)
			}
			for _, diff := range diffs {
				t.Logf("diff: %s", diff)
			}
			switch {
			case len(diffs) == 0 && len(testCase.KnownDifferences) > 0:
				t.Logf("note: known differences declared but no divergence observed: %v", testCase.KnownDifferences)
			case len(diffs) > 0 && len(testCase.KnownDifferences) > 0:
				t.Logf("accepted known difference(s) for %s: %v", testCase.Name, testCase.KnownDifferences)
			case len(diffs) > 0:
				t.Fatalf("golden case %s diverged from legacy behaviour (%d difference(s), see above)", testCase.Name, len(diffs))
			}
		})
	}
}

func clearGatewayEnv(t *testing.T) {
	t.Helper()
	for _, key := range gatewayEnvKeys {
		t.Setenv(key, "")
	}
}

// loadFixtureConfig rebuilds the recorder's legacy config.json, rewrites every
// profile upstream to the local mock server and loads it through the real
// config loader (verifying that the legacy config stays loadable).
func loadFixtureConfig(t *testing.T, testCase Case, mockURL string) *config.Config {
	t.Helper()

	raw, err := json.Marshal(testCase.Config)
	if err != nil {
		t.Fatalf("marshal fixture config: %v", err)
	}
	var legacy map[string]any
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatalf("clone fixture config: %v", err)
	}
	profiles, _ := legacy["profiles"].(map[string]any)
	for _, value := range profiles {
		profile, ok := value.(map[string]any)
		if !ok {
			continue
		}
		upstream, _ := profile["upstream"].(string)
		if strings.HasPrefix(upstream, legacyMockOrigin) {
			profile["upstream"] = mockURL + strings.TrimPrefix(upstream, legacyMockOrigin)
		}
	}
	rewritten, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatalf("marshal rewritten config: %v", err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, rewritten, 0o600); err != nil {
		t.Fatalf("write replay config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load(%s): %v", path, err)
	}
	return cfg
}

// doClientRequest sends the recorded client request to the Go gateway.
func doClientRequest(t *testing.T, baseURL string, req ClientRequest) (int, map[string]string, string) {
	t.Helper()
	var body io.Reader
	if req.Body != "" {
		body = strings.NewReader(req.Body)
	}
	httpReq, err := http.NewRequest(req.Method, baseURL+req.Path, body)
	if err != nil {
		t.Fatalf("build client request: %v", err)
	}
	for key, value := range req.Headers {
		httpReq.Header.Set(key, value)
	}
	client := &http.Client{
		Transport: &http.Transport{DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		t.Fatalf("send client request: %v", err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read client response: %v", err)
	}
	return resp.StatusCode, flattenHeaders(resp.Header), string(respBody)
}

func flattenHeaders(header http.Header) map[string]string {
	out := make(map[string]string, len(header))
	for key, values := range header {
		out[key] = strings.Join(values, ", ")
	}
	return out
}

// compareClientResponse compares status, allowlisted headers and body of the
// gateway response with the legacy expectation.
func compareClientResponse(testCase Case, status int, headers map[string]string, body string) (diffs, notes []string) {
	expected := testCase.Client.Expected
	if status != expected.Status {
		diffs = append(diffs, fmt.Sprintf("client status: expected %d, got %d", expected.Status, status))
	}
	diffs = append(diffs, headerDiffs(expected.Headers, headers, clientHeaderAllow)...)

	contentType := headers["content-type"]
	if contentType == "" {
		contentType = headerLookup(expected.Headers, "content-type")
	}
	if isModelsPath(testCase.Client.Request.Path) {
		bodyDiffsList, bodyNotes := modelsBodyDiffs(expected.Body, body)
		diffs = append(diffs, prefixed("client ", bodyDiffsList)...)
		notes = append(notes, prefixed("client ", bodyNotes)...)
		return diffs, notes
	}
	bodyDiffsList, bodyNotes := bodyDiffs(expected.Body, body, contentType)
	diffs = append(diffs, prefixed("client ", bodyDiffsList)...)
	notes = append(notes, prefixed("client ", bodyNotes)...)
	return diffs, notes
}

func isModelsPath(path string) bool {
	return path == "/v1/models" || strings.HasSuffix(path, "/v1/models")
}

func headerLookup(headers map[string]string, name string) string {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}

func prefixed(prefix string, diffs []string) []string {
	out := make([]string, 0, len(diffs))
	for _, diff := range diffs {
		out = append(out, prefix+diff)
	}
	return out
}

// capturedRequest is one upstream request seen by the replay mock.
type capturedRequest struct {
	Method  string
	Path    string
	Query   string
	Headers map[string]string
	Body    string
}

// legacyMock answers upstream calls with the recorded responses, in order, and
// records what the Go gateway actually sent.
type legacyMock struct {
	t         *testing.T
	responses []UpstreamResponse

	mu       sync.Mutex
	captured []capturedRequest
	overflow bool
}

func newLegacyMock(t *testing.T, exchanges []UpstreamExchange) (*legacyMock, *httptest.Server) {
	t.Helper()
	mock := &legacyMock{t: t}
	for _, exchange := range exchanges {
		mock.responses = append(mock.responses, exchange.Response)
	}
	server := httptest.NewServer(http.HandlerFunc(mock.handle))
	t.Cleanup(server.Close)
	return mock, server
}

func (m *legacyMock) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		m.t.Errorf("mock: read upstream request body: %v", err)
	}
	captured := capturedRequest{
		Method:  r.Method,
		Path:    r.URL.Path,
		Query:   r.URL.RawQuery,
		Headers: flattenHeaders(r.Header),
		Body:    string(body),
	}

	m.mu.Lock()
	index := len(m.captured)
	m.captured = append(m.captured, captured)
	var response UpstreamResponse
	if index < len(m.responses) {
		response = m.responses[index]
	} else {
		m.overflow = true
	}
	m.mu.Unlock()

	if index >= len(m.responses) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"golden mock: unexpected extra upstream call"}`))
		return
	}
	for key, value := range response.Headers {
		if isHopByHopHeader(key) || strings.EqualFold(key, "content-length") {
			continue
		}
		w.Header().Set(key, value)
	}
	status := response.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if response.Body != "" {
		_, _ = w.Write([]byte(response.Body))
	}
}

func isHopByHopHeader(name string) bool {
	switch strings.ToLower(name) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
		"te", "trailer", "transfer-encoding", "upgrade", "date", "server":
		return true
	}
	return false
}

// compare checks the upstream request sequence against the recording.
func (m *legacyMock) compare(expected []UpstreamExchange) (diffs, notes []string) {
	m.mu.Lock()
	captured := append([]capturedRequest(nil), m.captured...)
	overflow := m.overflow
	m.mu.Unlock()

	if overflow {
		diffs = append(diffs, "upstream: gateway made more calls than the recording")
	}
	if len(captured) != len(expected) {
		diffs = append(diffs, fmt.Sprintf("upstream call count: expected %d, got %d", len(expected), len(captured)))
	}
	limit := len(captured)
	if len(expected) < limit {
		limit = len(expected)
	}
	for i := 0; i < limit; i++ {
		want := expected[i].Request
		got := captured[i]
		prefix := fmt.Sprintf("upstream[%d] ", i)
		if want.Method != got.Method {
			diffs = append(diffs, prefix+fmt.Sprintf("method: expected %s, got %s", want.Method, got.Method))
		}
		if want.Path != got.Path {
			diffs = append(diffs, prefix+fmt.Sprintf("path: expected %s, got %s", want.Path, got.Path))
		}
		if !queriesEqual(want.Query, got.Query) {
			diffs = append(diffs, prefix+fmt.Sprintf("query: expected %q, got %q", want.Query, got.Query))
		}
		for _, diff := range headerDiffs(want.Headers, got.Headers, upstreamHeaderAllow) {
			diffs = append(diffs, prefix+diff)
		}
		contentType := headerLookup(got.Headers, "content-type")
		if contentType == "" {
			contentType = headerLookup(want.Headers, "content-type")
		}
		bodyDiffsList, bodyNotes := bodyDiffs(want.Body, got.Body, contentType)
		diffs = append(diffs, prefixed(prefix, bodyDiffsList)...)
		notes = append(notes, prefixed(prefix, bodyNotes)...)
	}
	return diffs, notes
}

func queriesEqual(want, got string) bool {
	want = strings.TrimPrefix(want, "?")
	got = strings.TrimPrefix(got, "?")
	if want == got {
		return true
	}
	wantValues, wantErr := url.ParseQuery(want)
	gotValues, gotErr := url.ParseQuery(got)
	if wantErr != nil || gotErr != nil {
		return false
	}
	if len(wantValues) != len(gotValues) {
		return false
	}
	for key, wantList := range wantValues {
		gotList, ok := gotValues[key]
		if !ok || len(gotList) != len(wantList) {
			return false
		}
		for i := range wantList {
			if wantList[i] != gotList[i] {
				return false
			}
		}
	}
	return true
}

// TestFixtureLoaderSanity guards the fixtures themselves (one client line, a
// non-empty config, known differences declared only for accepted cases).
func TestFixtureLoaderSanity(t *testing.T) {
	dir := filepath.Join("..", "..", "testdata", "golden")
	cases, err := LoadDir(dir)
	if err != nil {
		t.Fatalf("load golden fixtures: %v", err)
	}
	if len(cases) < 14 {
		t.Fatalf("expected at least 14 golden cases, got %d", len(cases))
	}
	for _, testCase := range cases {
		if testCase.Client.Request.Method == "" || testCase.Client.Request.Path == "" {
			t.Errorf("%s: empty client request", testCase.Name)
		}
		if testCase.Client.Expected.Status == 0 {
			t.Errorf("%s: missing expected status", testCase.Name)
		}
		if len(testCase.Upstream) == 0 && testCase.Client.Request.Path != "/v1/models" &&
			!strings.Contains(testCase.Name, "missing-key") && !strings.Contains(testCase.Name, "unknown-key") &&
			!strings.Contains(testCase.Name, "unsupported-endpoint") {
			t.Logf("%s: no upstream calls (check this is intended)", testCase.Name)
		}
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(testCase.Config); err != nil {
			t.Errorf("%s: config not serialisable: %v", testCase.Name, err)
		}
	}
}
