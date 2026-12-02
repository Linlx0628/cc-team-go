package upstreamquota

// 阶跃星辰 Step Plan：套餐额度只在控制台内部接口里，需要浏览器登录态
// （Oasis-Token / Oasis-Webid）。移植自旧版 token-monitor 的
// lib/upstream-quota-cloud.mjs。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

const (
	stepfunConsoleBase    = "https://platform.stepfun.com"
	stepfunRateLimitPath  = "/api/step.openapi.devcenter.Dashboard/QueryStepPlanRateLimit"
	stepfunPlanStatusPath = "/api/step.openapi.devcenter.Dashboard/GetStepPlanStatus"
	stepfunRefreshPath    = "/passport/proto.api.passport.v1.PassportService/RefreshToken"
	stepfunAppID          = "10300"
	// 推不出 device_id 时的兜底值（与官方网页版的公共 webid 一致）。
	stepfunDefaultWebID = "c8a1002d2c457e758785a9979832217c7c0b884c"
	stepfunUserAgent    = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36" +
		" (KHTML, like Gecko) Chrome/147.0.0.0 Safari/537.36"
)

var stepfunCookieTokenRe = regexp.MustCompile(`(?i)Oasis-Token=([^;'"\s]+)`)

// normalizeStepfunToken 把整段 Cookie、引号、URL 编码都洗成裸令牌。
func normalizeStepfunToken(raw string) string {
	s := strings.TrimSpace(raw)
	if m := stepfunCookieTokenRe.FindStringSubmatch(s); len(m) == 2 {
		s = m[1]
	}
	s = strings.Trim(s, `"'`)
	if strings.Contains(s, "%") {
		if decoded, err := url.QueryUnescape(s); err == nil {
			s = decoded
		}
	}
	return strings.TrimSpace(s)
}

// stepfunJWTDeviceID 从 JWT 载荷读 device_id（不验签，只读声明）。
func stepfunJWTDeviceID(jwt string) string {
	parts := strings.Split(strings.TrimSpace(jwt), ".")
	if len(parts) < 2 {
		return ""
	}
	payload := strings.ReplaceAll(parts[1], "-", "+")
	payload = strings.ReplaceAll(payload, "_", "/")
	for len(payload)%4 != 0 {
		payload += "="
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return ""
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	return strings.TrimSpace(stringOf(claims["device_id"]))
}

// stepfunWebIDForToken 令牌形如 <access>...<refresh>；device_id 在 refresh 段。
func stepfunWebIDForToken(token string) string {
	halves := strings.Split(token, "...")
	for i := len(halves) - 1; i >= 0; i-- {
		if id := stepfunJWTDeviceID(halves[i]); id != "" {
			return id
		}
	}
	return stepfunDefaultWebID
}

func stepfunConsoleHeaders(token, webid string) map[string]string {
	return map[string]string{
		"Content-Type":   "application/json",
		"oasis-appid":    stepfunAppID,
		"oasis-platform": "web",
		"oasis-webid":    webid,
		"User-Agent":     stepfunUserAgent,
		"Cookie":         "Oasis-Token=" + token + "; Oasis-Webid=" + webid,
	}
}

func stepfunConsolePost(ctx context.Context, s *Service, base, path, token, webid string, timeoutMS int) (*httpResult, error) {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	if b == "" {
		b = stepfunConsoleBase
	}
	return s.httpJSON(ctx, "POST", b+path, stepfunConsoleHeaders(token, webid), "{}", timeoutMS)
}

func stepfunRefreshConsoleToken(ctx context.Context, s *Service, base, token, webid string, timeoutMS int) (string, error) {
	h := stepfunConsoleHeaders(token, webid)
	h["oasis-token"] = token
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	if b == "" {
		b = stepfunConsoleBase
	}
	res, err := s.httpJSON(ctx, "POST", b+stepfunRefreshPath, h, "{}", timeoutMS)
	if err != nil {
		return "", err
	}
	if !res.OK {
		return "", fmt.Errorf("续期接口 HTTP %d", res.Status)
	}
	access := strings.TrimSpace(strField(mapOf(res.JSON["accessToken"]), "raw"))
	refresh := strings.TrimSpace(strField(mapOf(res.JSON["refreshToken"]), "raw"))
	if access == "" {
		return "", errors.New("续期接口没有返回 accessToken")
	}
	if refresh != "" {
		return access + "..." + refresh, nil
	}
	return access, nil
}

// runStepFunPlan 查询 Step Plan 的 5 小时 / 每周窗口或 Credit 池。
func runStepFunPlan(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	token := normalizeStepfunToken(cred.Extra["consoleToken"])
	if token == "" {
		token = normalizeStepfunToken(cred.Key)
	}
	if token == "" {
		return queryResult{}, errors.New("未配置阶跃星辰控制台令牌：登录 platform.stepfun.com，从 Cookie 复制 Oasis-Token，填到「控制台令牌」或 API Key 栏")
	}
	if strings.HasPrefix(token, "sk-") {
		return queryResult{}, errors.New("填的是 StepFun API Key（sk-…），不是控制台令牌；Step Plan 需要浏览器 Cookie 里的 Oasis-Token")
	}
	webid := strings.TrimSpace(cred.Extra["oasisWebid"])
	if webid == "" {
		webid = stepfunWebIDForToken(token)
	}
	base := baseOf(cred.BaseURL, stepfunConsoleBase)

	res, err := stepfunConsolePost(ctx, s, base, stepfunRateLimitPath, token, webid, env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	if res.Status == 401 || res.Status == 403 {
		// 令牌过期：用 refresh 段续一次；续期失败保留原始错误。
		if fresh, rerr := stepfunRefreshConsoleToken(ctx, s, base, token, webid, env.timeoutMS); rerr == nil {
			token = fresh
			// 续期后保留原 webid；原 webid 为空时再从新令牌推导。
			if strings.TrimSpace(cred.Extra["oasisWebid"]) == "" {
				webid = stepfunWebIDForToken(token)
			}
			res, err = stepfunConsolePost(ctx, s, base, stepfunRateLimitPath, token, webid, env.timeoutMS)
			if err != nil {
				return queryResult{}, runErr(err, cred)
			}
		}
	}
	if !res.OK {
		return queryResult{}, runErr(apiError(res, "（控制台令牌可能已过期：重新复制 Oasis-Token）"), cred)
	}
	items, warnings, perr := parseStepFunPlanRateLimit(res.JSON)
	if perr != nil {
		return queryResult{}, perr
	}
	// 套餐名只是展示信息，失败不影响额度。
	plan := ""
	if st, serr := stepfunConsolePost(ctx, s, base, stepfunPlanStatusPath, token, webid, env.timeoutMS); serr == nil && st.OK {
		plan = parseStepFunPlanStatus(st.JSON)
	}
	return queryResult{Items: items, Warnings: warnings, Plan: plan}, nil
}

// parseStepFunPlanRateLimit 兼容 Coding Plan 窗口与 Token Plan Credit 池两种载荷。
func parseStepFunPlanRateLimit(j map[string]any) ([]Item, []string, error) {
	if j == nil {
		j = map[string]any{}
	}
	if status, ok := numField(j, "status"); ok && status != 1 {
		msg := first(j, "message", "desc", "code")
		if s := strings.TrimSpace(strOr(msg, "")); s != "" {
			return nil, nil, fmt.Errorf("阶跃星辰控制台接口返回 status=%s：%s", fmtNum(status), s)
		}
		return nil, nil, fmt.Errorf("阶跃星辰控制台接口返回 status=%s", fmtNum(status))
	}
	leftOf := func(key string) *float64 {
		if v, ok := numField(j, key+"_usage_left_rate"); ok {
			return &v
		}
		return nil
	}
	resetOf := func(key string) *time.Time {
		return toEpoch(first(j, key+"_usage_reset_time"))
	}
	windows := []struct{ key, label string }{
		{"five_hour", "5 小时窗口"},
		{"weekly", "每周窗口"},
	}
	hasLiveWindow := false
	for _, w := range windows {
		if resetOf(w.key) != nil {
			hasLiveWindow = true
			break
		}
	}
	crl := mapOf(j["plan_credit_rate_limit"])
	buckets := sliceOf(crl["credit_buckets"])
	subRate, hasSub := numField(crl, "subscription_credit_left_rate")
	topupRate, hasTopup := numField(crl, "topup_credit_left_rate")
	planFamily, _ := numField(j, "plan_family")
	hasCreditPool := crl != nil && (hasSub || hasTopup || len(buckets) > 0)
	isCredit := !hasLiveWindow && (hasCreditPool || planFamily == 2)

	usedPercent := func(left float64) float64 {
		p := math.Round((1-left)*10000) / 100
		if p < 0 {
			return 0
		}
		if p > 100 {
			return 100
		}
		return p
	}

	items := []Item{}
	warnings := []string{}
	if !isCredit {
		for _, w := range windows {
			left := leftOf(w.key)
			resetAt := resetOf(w.key)
			if left == nil && resetAt == nil {
				continue
			}
			it := Item{
				ID: "stepfun-plan-" + w.key, Label: w.label, Kind: "quota",
				Unit: "%", ResetsAt: resetAt, Plan: true,
			}
			if left != nil {
				p := usedPercent(*left)
				it.Percent = &p
				it.Note = fmt.Sprintf("剩 %.1f%%", *left*100)
			}
			items = append(items, it)
		}
		if len(items) == 0 {
			warnings = append(warnings, "阶跃星辰控制台接口没有返回窗口或 Credit 数据（这个账号可能没有 Step Plan 套餐）")
		}
		return items, warnings, nil
	}

	// Credit 套餐：桶里给绝对值；订阅与加油包给各自的比例，不能相加。
	type bucket struct {
		total, residual float64
		expireAt        *time.Time
	}
	usable := []bucket{}
	for _, raw := range buckets {
		b := mapOf(raw)
		total, okTotal := numField(b, "credit_total")
		residual, okResidual := numField(b, "credit_residual")
		if !okTotal || !okResidual || total <= 0 || residual < 0 || residual > total {
			continue
		}
		usable = append(usable, bucket{total: total, residual: residual, expireAt: toEpoch(b["expire_at"])})
	}
	var leftRate *float64
	notes := []string{}
	if len(usable) > 0 {
		var total, residual float64
		var expireAt *time.Time
		for _, b := range usable {
			total += b.total
			residual += b.residual
			if b.expireAt != nil && (expireAt == nil || b.expireAt.Before(*expireAt)) {
				expireAt = b.expireAt
			}
		}
		if total > 0 {
			r := residual / total
			leftRate = &r
		}
		notes = append(notes, fmt.Sprintf("剩 %s / %s Credits", fmtNum(math.Round(residual)), fmtNum(math.Round(total))))
		if expireAt != nil {
			notes = append(notes, "Credit 至 "+bizDate(*expireAt))
		}
	} else if hasSub {
		r := subRate
		leftRate = &r
		notes = append(notes, fmt.Sprintf("订阅 Credit 剩 %.1f%%", subRate*100))
	} else if hasTopup {
		r := topupRate
		leftRate = &r
	}
	if len(usable) > 0 && hasSub {
		notes = append(notes, fmt.Sprintf("订阅 Credit 剩 %.1f%%", subRate*100))
	}
	if hasTopup && topupRate > 0 {
		notes = append(notes, fmt.Sprintf("加油包剩 %.1f%%", topupRate*100))
	}
	it := Item{ID: "stepfun-plan-credit", Label: "套餐 Credit", Kind: "quota", Unit: "%", Plan: true}
	if leftRate != nil {
		p := usedPercent(*leftRate)
		it.Percent = &p
	}
	if len(notes) > 0 {
		it.Note = strings.Join(notes, " · ")
	}
	if crl != nil {
		it.ResetsAt = toEpoch(crl["subscription_credit_reset_time"])
	}
	items = append(items, it)
	return items, warnings, nil
}

// parseStepFunPlanStatus 取套餐名（Plus / Mini 等），拿不到返回空串。
func parseStepFunPlanStatus(j map[string]any) string {
	if status, ok := numField(j, "status"); !ok || status != 1 {
		return ""
	}
	sub := mapOf(j["subscription"])
	return strings.TrimSpace(strField(sub, "name"))
}

func bizDate(t time.Time) string {
	return t.In(biztime.Location).Format("2006-01-02")
}
