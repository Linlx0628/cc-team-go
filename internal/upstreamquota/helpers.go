package upstreamquota

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ── 数值 / 时间 ─────────────────────────────────────────────────────────────

// num 复刻旧版 num()：空值 -> (0,false)；字符串去掉千分位后解析；非有限值视为缺失。
func num(v any) (float64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return 0, false
		}
		return f, true
	case string:
		s := strings.TrimSpace(strings.ReplaceAll(x, ",", ""))
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func fp(v float64) *float64 { return &v }

func roundTo(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}

func roundPtr(v float64, digits int) *float64 {
	r := roundTo(v, digits)
	return &r
}

// pctOf 复刻旧版 pctOf：优先用平台给的百分比，其次 used/total。
// 平台给 0–1 小数时乘 100；给 0–100 时原样（>100 截到 100）。
func pctOf(used, total, given *float64) *float64 {
	if given != nil {
		g := *given
		if g > 1.0001 {
			if g > 100 {
				g = 100
			}
			return roundPtr(g, 2)
		}
		return roundPtr(g*100, 2)
	}
	if used != nil && total != nil && *total > 0 {
		return roundPtr(*used / *total * 100, 2)
	}
	return nil
}

var epochStringRe = regexp.MustCompile(`[T:-]`)

// toEpoch 复刻旧版 toEpochMs：字符串按时间解析，数字小于 1e11 视为秒。
func toEpoch(v any) *time.Time {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return nil
		}
		if !epochStringRe.MatchString(s) || isAllDigits(s) {
			n, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return nil
			}
			return epochFromNumber(n)
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, s); err == nil {
				u := t.UTC()
				return &u
			}
		}
		return nil
	default:
		n, ok := num(v)
		if !ok {
			return nil
		}
		return epochFromNumber(n)
	}
}

func epochFromNumber(n float64) *time.Time {
	if n <= 0 {
		return nil
	}
	var t time.Time
	if n < 1e11 {
		sec := int64(n)
		t = time.Unix(sec, int64((n-float64(sec))*1e9))
	} else {
		ms := int64(n)
		t = time.Unix(0, ms*int64(time.Millisecond))
	}
	t = t.UTC()
	return &t
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// relTo 把「还有 N 秒」折算成绝对时间。
func relTo(v any, now time.Time) *time.Time {
	n, ok := num(v)
	if !ok || n <= 0 {
		return nil
	}
	t := now.Add(time.Duration(n * float64(time.Second))).UTC()
	return &t
}

// ── 字符串 / 脱敏 ───────────────────────────────────────────────────────────

// maskKey 复刻旧版 maskKey：<=8 位留前 2 位，否则留前 4 后 4。
func maskKey(k string) string {
	s := strings.TrimSpace(k)
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= 8 {
		return string(r[:2]) + "***"
	}
	return string(r[:4]) + "***" + string(r[len(r)-4:])
}

// redact 把消息里出现的完整密钥替换成脱敏值。
func redact(msg string, secrets ...string) string {
	for _, sec := range secrets {
		sec = strings.TrimSpace(sec)
		if len(sec) < 6 {
			continue
		}
		msg = strings.ReplaceAll(msg, sec, maskKey(sec))
		msg = strings.ReplaceAll(msg, url.QueryEscape(sec), maskKey(sec))
	}
	return msg
}

func snippet(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) > 200 {
		return string(r[:200])
	}
	return s
}

// reasonKey 去掉「XXX 接口失败：」这类前缀，用于合并重复原因。
func reasonKey(s string) string {
	s = strings.TrimSpace(s)
	re := regexp.MustCompile(`^[^：]{0,32}(接口失败|查询失败|失败)：`)
	return re.ReplaceAllString(s, "")
}

func joinReasons(list []string, fallback string) string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		k := reasonKey(s)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
	}
	if len(out) == 0 {
		return fallback
	}
	return strings.Join(out, "；")
}

func fmtNum(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func fmtNumOr(v any, missing string) string {
	if f, ok := num(v); ok {
		return fmtNum(f)
	}
	return missing
}

func strOr(v any, fallback string) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

func pad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// ── JSON 取值 ───────────────────────────────────────────────────────────────

func mapOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func sliceOf(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

// first 返回第一个存在的字段（用于兼容多种命名）。
func first(m map[string]any, keys ...string) any {
	if m == nil {
		return nil
	}
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func numField(m map[string]any, keys ...string) (float64, bool) {
	return num(first(m, keys...))
}

func strField(m map[string]any, keys ...string) string {
	v := first(m, keys...)
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func boolField(m map[string]any, keys ...string) (bool, bool) {
	v := first(m, keys...)
	if b, ok := v.(bool); ok {
		return b, true
	}
	return false, false
}

// ── HTTP ────────────────────────────────────────────────────────────────────

type httpResult struct {
	Status int
	OK     bool
	Body   string
	JSON   map[string]any
	Header http.Header
}

// apiError 复刻旧版 apiError：HTTP 状态 + 可选提示 + 截断后的响应体。
func apiError(r *httpResult, extra string) error {
	msg := fmt.Sprintf("HTTP %d", r.Status)
	if extra != "" {
		msg += " " + extra
	}
	s := snippet(r.Body)
	if s == "" {
		s = "(空响应)"
	}
	return fmt.Errorf("%s: %s", msg, s)
}

func (s *Service) httpJSON(ctx context.Context, method, rawURL string, headers map[string]string, body string, timeoutMS int) (*httpResult, error) {
	ms := timeoutMS
	if ms < 1000 {
		ms = 1000
	}
	cctx, cancel := context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
	defer cancel()

	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(cctx, method, rawURL, rdr)
	if err != nil {
		return nil, fmt.Errorf("请求失败：%v", err)
	}
	host := ""
	for k, v := range headers {
		if strings.EqualFold(k, "Host") {
			host = v
			continue
		}
		req.Header.Set(k, v)
	}
	if host != "" {
		req.Host = host
	}

	resp, err := s.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || cctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("请求超时（%dms）", ms)
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, fmt.Errorf("请求超时（%dms）", ms)
		}
		return nil, fmt.Errorf("请求失败：%v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取响应失败：%v", err)
	}
	res := &httpResult{
		Status: resp.StatusCode,
		OK:     resp.StatusCode >= 200 && resp.StatusCode < 300,
		Body:   string(raw),
		Header: resp.Header,
	}
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) == nil {
		res.JSON = parsed
	}
	return res, nil
}

// ── URL / 签名 ──────────────────────────────────────────────────────────────

// percentEncode 等价于 JS 的 encodeURIComponent + 转义 !'()*（RFC3986），
// 阿里云与火山 V4 都要求这套编码。
func percentEncode(s string) string {
	e := url.QueryEscape(s)
	e = strings.ReplaceAll(e, "+", "%20")
	return e
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key, data string) []byte {
	h := hmac.New(sha256.New, []byte(key))
	h.Write([]byte(data))
	return h.Sum(nil)
}

func hmacSHA1(key, data string) []byte {
	h := hmac.New(sha1.New, []byte(key))
	h.Write([]byte(data))
	return h.Sum(nil)
}

func hmacHex(key, data string) string {
	return hex.EncodeToString(hmacSHA256(key, data))
}

func normalizeBase(raw, fallback string) (base, host string, err error) {
	b := strings.TrimSpace(raw)
	if b == "" {
		b = fallback
	}
	b = strings.TrimRight(b, "/")
	u, perr := url.Parse(b)
	if perr != nil || u.Scheme == "" || u.Host == "" {
		return "", "", fmt.Errorf("接入点不是合法的 URL：%s", raw)
	}
	return b, u.Host, nil
}

func baseOf(baseURL, fallback string) string {
	b := strings.TrimSpace(baseURL)
	if b == "" {
		b = fallback
	}
	return strings.TrimRight(b, "/")
}

// siteBaseFromUpstream 从方案的上游地址推导站点根地址（去掉厂商固定路径尾巴）。
func siteBaseFromUpstream(upstream string) string {
	u, err := url.Parse(strings.TrimSpace(upstream))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	// 反复剥离厂商固定尾巴：/api/coding/v3、/anthropic、/v1 等，可能层层叠加。
	tailRe := regexp.MustCompile(`(/apps/anthropic|/api/coding(/v\d+)?|/anthropic|/responses|/chat/completions|/messages|/step_plan|/v\d+|/api)+$`)
	for {
		np := tailRe.ReplaceAllString(p, "")
		if np == p {
			break
		}
		p = strings.TrimRight(np, "/")
	}
	return u.Scheme + "://" + u.Host + p
}

// sortedKeys 返回 map 的有序 key，保证输出稳定。
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
