// Package golden replays behaviour fixtures recorded from the legacy Node
// gateway (token-monitor/server.mjs) against the Go gateway implementation.
//
// A fixture is one NDJSON file per scenario (testdata/golden/<case>.ndjson):
//
//	{"type":"case",       ...}   // 1 line: metadata + the full legacy config.json
//	{"type":"upstream",   ...}   // N lines: every upstream request/response, in order
//	{"type":"client",     ...}   // 1 line: the client request and the gateway response
//
// The legacy recorder (scripts/record-old.sh) produces these files from a real
// run of the old server; replay_test.go feeds the same client request into the
// Go gateway with an httptest mock that answers with the recorded upstream
// responses, then compares client-visible behaviour and upstream requests.
package golden

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Case is one recorded golden scenario.
type Case struct {
	// File is the fixture path (for messages).
	File string
	// Name / Description / RecordedAt come from the "case" line.
	Name        string
	Description string
	RecordedAt  string
	// Legacy records the recorder environment (informational only).
	Legacy map[string]any
	// Config is the complete legacy config.json used for the recording. Replay
	// rewrites every profile upstream origin to the local httptest mock.
	Config map[string]any
	// KnownDifferences lists accepted divergences from the legacy behaviour;
	// when non-empty a mismatch is logged instead of failing (see docs/golden.md).
	KnownDifferences []string
	// Upstream holds the upstream exchanges in call order.
	Upstream []UpstreamExchange
	// Client holds the single client exchange.
	Client ClientExchange
}

// UpstreamExchange is one upstream request/response pair captured at record time.
type UpstreamExchange struct {
	Index    int              `json:"index"`
	Request  UpstreamRequest  `json:"request"`
	Response UpstreamResponse `json:"response"`
}

// UpstreamRequest is the request the legacy gateway sent to the upstream.
type UpstreamRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   string            `json:"query"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// UpstreamResponse is the response the mock upstream returned at record time.
type UpstreamResponse struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// ClientExchange is the client request and the gateway's response.
type ClientExchange struct {
	Request  ClientRequest  `json:"request"`
	Expected ClientExpected `json:"expected"`
}

// ClientRequest is the request the recorder sent to the legacy gateway.
type ClientRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// ClientExpected is what the legacy gateway returned to the client.
type ClientExpected struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

type caseLine struct {
	Type             string         `json:"type"`
	Name             string         `json:"name"`
	Description      string         `json:"description"`
	RecordedAt       string         `json:"recordedAt"`
	Legacy           map[string]any `json:"legacy"`
	Config           map[string]any `json:"config"`
	KnownDifferences []string       `json:"knownDifferences"`
}

type upstreamLine struct {
	Type     string           `json:"type"`
	Index    int              `json:"index"`
	Request  UpstreamRequest  `json:"request"`
	Response UpstreamResponse `json:"response"`
}

type clientLine struct {
	Type     string         `json:"type"`
	Request  ClientRequest  `json:"request"`
	Expected ClientExpected `json:"expected"`
}

// LoadDir loads every *.ndjson fixture in dir, sorted by file name.
func LoadDir(dir string) ([]Case, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read fixture dir %s: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ndjson") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, fmt.Errorf("no *.ndjson fixtures in %s", dir)
	}
	cases := make([]Case, 0, len(names))
	for _, name := range names {
		c, err := LoadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		cases = append(cases, c)
	}
	return cases, nil
}

// LoadFile loads one NDJSON fixture file.
func LoadFile(path string) (Case, error) {
	f, err := os.Open(path)
	if err != nil {
		return Case{}, fmt.Errorf("open fixture %s: %w", path, err)
	}
	defer f.Close()

	c := Case{File: path}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	seenCase, seenClient := false, false
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &head); err != nil {
			return Case{}, fmt.Errorf("%s:%d: invalid JSON: %w", path, lineNo, err)
		}
		switch head.Type {
		case "case":
			if seenCase {
				return Case{}, fmt.Errorf("%s:%d: duplicate case line", path, lineNo)
			}
			var cl caseLine
			if err := json.Unmarshal([]byte(line), &cl); err != nil {
				return Case{}, fmt.Errorf("%s:%d: case line: %w", path, lineNo, err)
			}
			c.Name = cl.Name
			c.Description = cl.Description
			c.RecordedAt = cl.RecordedAt
			c.Legacy = cl.Legacy
			c.Config = cl.Config
			c.KnownDifferences = cl.KnownDifferences
			seenCase = true
		case "upstream":
			var ul upstreamLine
			if err := json.Unmarshal([]byte(line), &ul); err != nil {
				return Case{}, fmt.Errorf("%s:%d: upstream line: %w", path, lineNo, err)
			}
			c.Upstream = append(c.Upstream, UpstreamExchange{Index: ul.Index, Request: ul.Request, Response: ul.Response})
		case "client":
			if seenClient {
				return Case{}, fmt.Errorf("%s:%d: duplicate client line", path, lineNo)
			}
			var cl clientLine
			if err := json.Unmarshal([]byte(line), &cl); err != nil {
				return Case{}, fmt.Errorf("%s:%d: client line: %w", path, lineNo, err)
			}
			c.Client = ClientExchange{Request: cl.Request, Expected: cl.Expected}
			seenClient = true
		default:
			return Case{}, fmt.Errorf("%s:%d: unknown line type %q", path, lineNo, head.Type)
		}
	}
	if err := scanner.Err(); err != nil {
		return Case{}, fmt.Errorf("read fixture %s: %w", path, err)
	}
	if !seenCase {
		return Case{}, fmt.Errorf("%s: missing case line", path)
	}
	if !seenClient {
		return Case{}, fmt.Errorf("%s: missing client line", path)
	}
	if c.Name == "" {
		return Case{}, fmt.Errorf("%s: case name is empty", path)
	}
	if c.Config == nil {
		return Case{}, fmt.Errorf("%s: case config is empty", path)
	}
	return c, nil
}
