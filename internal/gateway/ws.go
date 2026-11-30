package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"cc-team-go/internal/config"
	"cc-team-go/internal/schedule"
)

const (
	wsGUID         = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSFrameSize = 64 << 20
)

// isWebSocketUpgrade reports whether the request asks for the Codex remote
// compact WebSocket channel (GET /v1/responses with Upgrade: websocket).
func isWebSocketUpgrade(r *http.Request) bool {
	if r == nil || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, part := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(part), "upgrade") {
			return true
		}
	}
	return false
}

// handleWSCompact upgrades GET /v1/responses (or /{suffix}/v1/responses) to a
// WebSocket and dispatches each response.create frame through the regular
// proxy path. One frame is processed at a time; SSE data lines become one
// text frame each (the legacy WsResponder behaviour).
//
// Remote compact v2 is translated both ways: replayed compaction items are
// rewritten to messages, and the response gets exactly one synthesized
// `compaction` output item (see compact.go).
func (g *Gateway) handleWSCompact(w http.ResponseWriter, r *http.Request, ib inbound) {
	cfg := g.config()
	if cfg == nil {
		http.Error(w, "gateway is not configured", http.StatusInternalServerError)
		return
	}
	apiKey := apiKeyFromRequest(r)
	if qk := strings.TrimSpace(r.URL.Query().Get("key")); qk != "" {
		apiKey = qk
	}
	if apiKey == "" || apiKey == "unknown" || !g.keyKnown(cfg, apiKey) {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	rc := &proxyRequest{RequestContext: RequestContext{APIKey: apiKey, Header: r.Header.Clone()}}
	rc.UserKey = resolveUserKey(cfg, apiKey)
	rc.SuperUser = g.superUser(cfg, apiKey, rc.UserKey)
	if !g.wsAccessible(cfg, ib, rc) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket unsupported", http.StatusInternalServerError)
		return
	}
	conn, brw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	if _, err := fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept); err != nil {
		_ = conn.Close()
		return
	}
	if err := brw.Flush(); err != nil {
		_ = conn.Close()
		return
	}
	ws := &wsConn{conn: conn, br: brw.Reader, bw: brw.Writer}
	defer func() { _ = conn.Close() }()
	for {
		msg, err := ws.readMessage(maxWSFrameSize)
		if err != nil {
			return
		}
		payload, ok := prepareWSFramePayload(msg)
		if !ok {
			continue
		}
		compact := IsCompactionRequest(payload)
		if compact {
			if translated, changed := TranslateCompactionInputItems(payload); changed {
				payload = translated
			}
		}
		reqCtx, cancel := context.WithCancel(r.Context())
		req := &http.Request{
			Method:     http.MethodPost,
			URL:        &url.URL{Path: r.URL.Path, RawQuery: r.URL.RawQuery},
			Header:     wsFrameHeaders(r.Header, apiKey),
			Body:       io.NopCloser(bytes.NewReader(payload)),
			Host:       r.Host,
			RemoteAddr: r.RemoteAddr,
			RequestURI: r.URL.RequestURI(),
		}
		req = req.WithContext(reqCtx)
		responder := newWSResponder(ws)
		if compact {
			responder.compact = &compactState{}
		}
		g.handleProxy(responder, req, ib)
		responder.finish()
		cancel()
		if ws.err != nil {
			return
		}
	}
}

// wsAccessible is the handshake-time authorization check: the key must be
// allowed to use at least one matching responses-protocol profile. The frame
// path then re-runs the full door gate inside handleProxy.
// keyKnown reports whether the virtual key exists anywhere in the config. The
// WS endpoint hides itself from unknown keys exactly like the HTTP proxy does.
func (g *Gateway) keyKnown(cfg *config.Config, key string) bool {
	if key == "" || key == "unknown" {
		return false
	}
	if cfg.Users[key] != nil {
		return true
	}
	for _, p := range cfg.Profiles {
		if p == nil {
			continue
		}
		if _, ok := p.Users[key]; ok {
			return true
		}
	}
	return false
}

func (g *Gateway) wsAccessible(cfg *config.Config, ib inbound, rc *proxyRequest) bool {
	if ib.Suffix != "" {
		p := profileBySuffix(cfg, ib.Suffix)
		if p == nil || p.Protocol != config.ProtocolResponses {
			return false
		}
		ok, _ := g.canUseProfile(cfg, p, rc, rc.APIKey)
		return ok
	}
	group, _ := schedule.Resolve(cfg, config.ProtocolResponses, g.now())
	members := schedule.GroupMembers(cfg, config.ProtocolResponses, group)
	if len(members) == 0 {
		members = schedule.BaseMembers(cfg, config.ProtocolResponses)
	}
	for _, name := range members {
		p := cfg.Profiles[name]
		if p == nil || p.Protocol != config.ProtocolResponses {
			continue
		}
		if ok, _ := g.canUseProfile(cfg, p, rc, rc.APIKey); ok {
			return true
		}
	}
	return false
}

// prepareWSFramePayload turns a response.create frame into a proxy request
// body: drop the dispatch wrapper type, force streaming.
func prepareWSFramePayload(msg []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(msg))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, false
	}
	if typ, ok := obj["type"].(string); ok && typ == "response.create" {
		delete(obj, "type")
	}
	obj["stream"] = true
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

// wsFrameHeaders clones the upgrade headers into request headers: WebSocket
// handshake headers are dropped and the virtual key is forwarded.
func wsFrameHeaders(in http.Header, apiKey string) http.Header {
	out := make(http.Header, len(in)+2)
	for k, vv := range in {
		canonical := http.CanonicalHeaderKey(k)
		if isHopByHop(canonical) || strings.HasPrefix(canonical, "Sec-Websocket-") {
			continue
		}
		for _, v := range vv {
			out.Add(canonical, v)
		}
	}
	out.Set("Authorization", "Bearer "+apiKey)
	out.Set("Content-Type", "application/json")
	return out
}

// wsResponder adapts the proxy's http.ResponseWriter usage onto WebSocket text
// frames: SSE data payloads are forwarded one frame at a time; an error body
// becomes the legacy {type:"error",error:{...}} envelope.
type wsResponder struct {
	ws      *wsConn
	header  http.Header
	status  int
	buf     bytes.Buffer
	sent    int
	compact *compactState
}

func newWSResponder(ws *wsConn) *wsResponder {
	return &wsResponder{ws: ws, header: make(http.Header)}
}

func (r *wsResponder) Header() http.Header { return r.header }

func (r *wsResponder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (r *wsResponder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	_, _ = r.buf.Write(p)
	if r.status < 400 {
		r.drain(false)
	}
	if r.ws.err != nil {
		return 0, r.ws.err
	}
	return len(p), nil
}

func (r *wsResponder) Flush() {
	if r.status < 400 {
		r.drain(false)
	}
}

func (r *wsResponder) drain(final bool) {
	for {
		data := r.buf.Bytes()
		idx := bytes.Index(data, []byte("\n\n"))
		if idx < 0 {
			if final {
				block := bytes.TrimSpace(data)
				if len(block) > 0 {
					r.emitSSEBlock(block)
					// Fallback: an upstream that ignored stream:true and
					// returned a single JSON object still gets one frame.
					if r.sent == 0 && json.Valid(block) {
						if err := r.ws.writeText(block); err == nil {
							r.sent++
						}
					}
				}
				r.buf.Reset()
			}
			return
		}
		block := data[:idx]
		r.buf.Next(idx + 2)
		r.emitSSEBlock(block)
	}
}

func (r *wsResponder) emitSSEBlock(block []byte) {
	for _, line := range bytes.Split(block, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if len(payload) == 0 || !json.Valid(payload) || bytes.Equal(payload, []byte(`"[DONE]"`)) {
			continue
		}
		if r.compact != nil {
			payload = TransformCompactPayload(payload, r.compact)
		}
		if err := r.ws.writeText(payload); err != nil {
			return
		}
		r.sent++
	}
}

// finish flushes trailing bytes and converts a buffered error body into the
// WebSocket error envelope.
func (r *wsResponder) finish() {
	if r.ws.err != nil {
		return
	}
	if r.status >= 400 {
		body := bytes.TrimSpace(r.buf.Bytes())
		code, message := "", ""
		var m map[string]any
		if len(body) > 0 && json.Unmarshal(body, &m) == nil {
			switch e := m["error"].(type) {
			case map[string]any:
				if c, ok := e["code"].(string); ok {
					code = c
				}
				if c, ok := e["type"].(string); ok && code == "" {
					code = c
				}
				if s, ok := e["message"].(string); ok {
					message = s
				}
			case string:
				message = e
			}
		}
		if message == "" {
			message = string(body)
			if len(message) > 500 {
				message = message[:500]
			}
		}
		if message == "" {
			message = http.StatusText(r.status)
		}
		if code == "" {
			code = "gateway_error"
		}
		_ = r.ws.writeJSON(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    code,
				"code":    code,
				"message": message,
			},
		})
		return
	}
	r.drain(true)
}

// ---------- RFC6455 primitives ----------

type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	bw   *bufio.Writer
	mu   sync.Mutex
	err  error
}

// readMessage reads one complete (possibly fragmented) text/binary message.
func (c *wsConn) readMessage(max int64) ([]byte, error) {
	var msg []byte
	for {
		fin, opcode, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case 0x8: // close
			_ = c.writeFrame(0x8, nil)
			return nil, io.EOF
		case 0x9: // ping
			_ = c.writeFrame(0xA, payload)
			continue
		case 0xA: // pong
			continue
		case 0x0, 0x1, 0x2: // continuation / text / binary
			if int64(len(msg))+int64(len(payload)) > max {
				return nil, errors.New("ws: message too large")
			}
			msg = append(msg, payload...)
			if fin {
				return msg, nil
			}
		default:
			return nil, fmt.Errorf("ws: unsupported opcode %d", opcode)
		}
	}
}

func (c *wsConn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(c.br, hdr[:]); err != nil {
		return
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := int64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var b [2]byte
		if _, err = io.ReadFull(c.br, b[:]); err != nil {
			return
		}
		length = int64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err = io.ReadFull(c.br, b[:]); err != nil {
			return
		}
		v := binary.BigEndian.Uint64(b[:])
		if v > uint64(maxWSFrameSize) {
			err = errors.New("ws: frame too large")
			return
		}
		length = int64(v)
	}
	if length < 0 || length > maxWSFrameSize {
		err = errors.New("ws: frame too large")
		return
	}
	if !masked {
		err = errors.New("ws: client frame not masked")
		return
	}
	var mask [4]byte
	if _, err = io.ReadFull(c.br, mask[:]); err != nil {
		return
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return fin, opcode, payload, nil
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	hdr := make([]byte, 0, 10)
	hdr = append(hdr, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 65535:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		hdr = append(hdr, b[:]...)
	}
	if _, err := c.bw.Write(hdr); err != nil {
		c.err = err
		return err
	}
	if _, err := c.bw.Write(payload); err != nil {
		c.err = err
		return err
	}
	if err := c.bw.Flush(); err != nil {
		c.err = err
		return err
	}
	return nil
}

func (c *wsConn) writeText(p []byte) error { return c.writeFrame(0x1, p) }

func (c *wsConn) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeText(data)
}
