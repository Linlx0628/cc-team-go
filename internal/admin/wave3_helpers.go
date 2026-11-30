package admin

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/biztime"
)

// today returns the current Beijing date (YYYY-MM-DD).
func (s *Server) today() string { return biztime.Date(s.now()) }

// nowISO returns the current instant as an RFC3339 string.
func (s *Server) nowISO() string { return s.now().UTC().Format(time.RFC3339) }

// nowMillis returns the current instant as Unix milliseconds.
func (s *Server) nowMillis() int64 { return s.now().UnixMilli() }

// auditCategory records an administrative action with an explicit category.
// Audit failures never fail the request they describe.
func (s *Server) auditCategory(r *http.Request, category, action, target, detail string) {
	if strings.TrimSpace(category) == "" {
		category = "admin"
	}
	entry := auditEntry{
		Actor:    s.actor(r),
		Action:   action,
		Target:   target,
		Detail:   detail,
		IP:       auth.ClientIP(r, s.cfg.Current().Server.TrustProxyHeaders),
		Category: category,
	}
	if err := s.audit.insert(r.Context(), entry); err != nil {
		s.log.Warn("audit insert failed", "action", action, "err", err)
	}
}

// decodeBody reads and decodes a JSON object request body with a size cap and
// writes the error response itself when the body is missing or invalid.
func decodeBody(w http.ResponseWriter, r *http.Request, maxBytes int64) (map[string]any, bool) {
	raw, err := readBody(w, r, maxBytes)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body is too large")
			return nil, false
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "could not read request body")
		return nil, false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is required")
		return nil, false
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return nil, false
	}
	if body == nil {
		body = map[string]any{}
	}
	return body, true
}

// numberInt64 converts a JSON number or numeric string into an int64.
func numberInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case nil:
		return 0, false
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return 0, false
		}
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return i, err == nil
	default:
		return 0, false
	}
}

// numberFloat converts a JSON number or numeric string into a float64.
func numberFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case nil:
		return 0, false
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

// stringField returns the first present string value among keys, trimmed.
func stringField(body map[string]any, keys ...string) string {
	for _, key := range keys {
		if raw, ok := body[key]; ok {
			if text, ok := raw.(string); ok {
				return strings.TrimSpace(text)
			}
		}
	}
	return ""
}

// validDate reports whether value is a Beijing calendar date (YYYY-MM-DD).
func validDate(value string) bool {
	if strings.TrimSpace(value) == "" {
		return false
	}
	_, err := biztime.ParseDate(strings.TrimSpace(value))
	return err == nil
}

// sortedKeys returns map keys in deterministic order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// pointsRounded renders a billing-weighted token amount as points rounded to
// two decimals for display.
func pointsRounded(weighted int64) float64 {
	return math.Round(float64(weighted)/100) / 100
}

// pointsExact is the same two-decimal rendering; kept as a named field for
// clients that want to distinguish exactness from an integer approximation.
func pointsExact(weighted int64) float64 { return pointsRounded(weighted) }
