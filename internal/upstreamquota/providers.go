package upstreamquota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

const chromeUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/152.0.0.0 Safari/537.36"

// runErr 统一把错误里的密钥替换成脱敏值，避免上游回显 Key。
func runErr(err error, cred *credential) error {
	if err == nil {
		return nil
	}
	if cred == nil {
		return err
	}
	return errors.New(redact(err.Error(), cred.Key, cred.Secret))
}

// originOf 取 scheme://host：控制台私有接口不能带上模型 API 的路径前缀。
func originOf(raw, fallback string) (origin, host string, err error) {
	base, host, err := normalizeBase(raw, fallback)
	if err != nil {
		return "", "", err
	}
	u, perr := url.Parse(base)
	if perr != nil || u.Scheme == "" || u.Host == "" {
		return "", "", fmt.Errorf("接入点不是合法的 URL：%s", raw)
	}
	return u.Scheme + "://" + u.Host, u.Host, nil
}

func bearerHeaders(key string) map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + key,
		"Accept":        "application/json",
	}
}

func ptrIfOK(v float64, ok bool) *float64 {
	if !ok {
		return nil
	}
	return fp(v)
}

func hasAny(m map[string]any, keys ...string) bool { return first(m, keys...) != nil }

// ── DeepSeek ────────────────────────────────────────────────────────────────

func runDeepSeek(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	base := baseOf(cred.BaseURL, "https://api.deepseek.com")
	res, err := s.httpJSON(ctx, "GET", base+"/user/balance", bearerHeaders(cred.Key), "", env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	if !res.OK {
		return queryResult{}, runErr(apiError(res, ""), cred)
	}
	items, perr := parseDeepSeekBalance(res.JSON)
	if perr != nil {
		return queryResult{}, perr
	}
	return queryResult{Items: items}, nil
}

func parseDeepSeekBalance(j map[string]any) ([]Item, error) {
	infos := sliceOf(j["balance_infos"])
	if len(infos) == 0 {
		return nil, errors.New("响应里没有 balance_infos")
	}
	available := true
	if b, ok := boolField(j, "is_available"); ok {
		available = b
	}
	out := make([]Item, 0, len(infos))
	for _, raw := range infos {
		b := mapOf(raw)
		if b == nil {
			continue
		}
		total, ok := numField(b, "total_balance")
		if !ok {
			continue
		}
		unit := strOr(first(b, "currency"), "CNY")
		note := fmt.Sprintf("赠金 %s / 充值 %s",
			fmtNumOr(first(b, "granted_balance"), "—"),
			fmtNumOr(first(b, "topped_up_balance"), "—"))
		out = append(out, Item{
			ID:        "balance-" + unit,
			Label:     "账户余额（含赠金）",
			Kind:      "balance",
			Total:     fp(total),
			Remaining: fp(total),
			Unit:      unit,
			Available: &available,
			Note:      note,
		})
	}
	if len(out) == 0 {
		return nil, errors.New("响应里没有可识别的余额")
	}
	return out, nil
}

// ── 阶跃星辰 ────────────────────────────────────────────────────────────────

func runStepFun(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	base := baseOf(cred.BaseURL, "https://api.stepfun.com")
	res, err := s.httpJSON(ctx, "GET", base+"/v1/accounts", bearerHeaders(cred.Key), "", env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	if !res.OK {
		return queryResult{}, runErr(apiError(res, ""), cred)
	}
	items, perr := parseStepFunAccount(res.JSON)
	if perr != nil {
		return queryResult{}, perr
	}
	return queryResult{Items: items}, nil
}

func parseStepFunAccount(j map[string]any) ([]Item, error) {
	balance, ok := numField(j, "balance")
	if !ok {
		return nil, errors.New("响应里没有 balance")
	}
	label := "预付费账户余额"
	if strField(j, "type") == "postpaid" {
		label = "后付费账户余额"
	}
	return []Item{{
		ID:        "balance",
		Label:     label,
		Kind:      "balance",
		Total:     fp(balance),
		Remaining: fp(balance),
		Unit:      "CNY",
		Note: fmt.Sprintf("累计充值 %s / 累计赠送 %s",
			fmtNumOr(first(j, "total_cash_balance"), "—"),
			fmtNumOr(first(j, "total_voucher_balance"), "—")),
	}}, nil
}

// ── 月之暗面 ────────────────────────────────────────────────────────────────

func runMoonshot(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	base := baseOf(cred.BaseURL, "https://api.moonshot.cn")
	res, err := s.httpJSON(ctx, "GET", base+"/v1/users/me/balance", bearerHeaders(cred.Key), "", env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	if !res.OK {
		return queryResult{}, runErr(apiError(res, ""), cred)
	}
	j := mapOf(first(res.JSON, "data"))
	if j == nil {
		j = res.JSON
	}
	avail, ok := numField(j, "available_balance")
	if !ok {
		return queryResult{}, errors.New("响应里没有 available_balance")
	}
	return queryResult{Items: []Item{{
		ID:        "balance",
		Label:     "可用余额",
		Kind:      "balance",
		Total:     fp(avail),
		Remaining: fp(avail),
		Unit:      "CNY",
		Note: fmt.Sprintf("代金券 %s / 现金 %s",
			fmtNumOr(first(j, "voucher_balance"), "—"),
			fmtNumOr(first(j, "cash_balance"), "—")),
	}}}, nil
}

// ── OpenRouter ─────────────────────────────────────────────────────────────

func runOpenRouter(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	base := baseOf(cred.BaseURL, "https://openrouter.ai")
	res, err := s.httpJSON(ctx, "GET", base+"/api/v1/credits", bearerHeaders(cred.Key), "", env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	if !res.OK {
		return queryResult{}, runErr(apiError(res, ""), cred)
	}
	items, perr := parseOpenRouterCredits(res.JSON)
	if perr != nil {
		return queryResult{}, perr
	}
	return queryResult{Items: items}, nil
}

func parseOpenRouterCredits(j map[string]any) ([]Item, error) {
	m := mapOf(first(j, "data"))
	if m == nil {
		m = j
	}
	total, ok := numField(m, "total_credits")
	if !ok {
		return nil, errors.New("响应里没有 total_credits")
	}
	used, hasUsed := numField(m, "total_usage")
	usedPtr := ptrIfOK(used, hasUsed)
	remaining := total
	if hasUsed {
		remaining = total - used
	}
	remaining = roundTo(remaining, 6)
	return []Item{{
		ID:        "credits",
		Label:     "剩余额度",
		Kind:      "balance",
		Total:     fp(total),
		Used:      usedPtr,
		Remaining: fp(remaining),
		Unit:      "USD",
		Percent:   pctOf(usedPtr, fp(total), nil),
		Note:      fmt.Sprintf("已用 %s USD", fmtNumOr(first(m, "total_usage"), "—")),
	}}, nil
}

// ── 智谱 GLM ───────────────────────────────────────────────────────────────

var glmPlanUnits = []int{3, 6}

func runGLM(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	if cred.Key == "" {
		return queryResult{}, errors.New("未配置智谱 API Key")
	}
	base, host, err := originOf(cred.BaseURL, "https://open.bigmodel.cn")
	if err != nil {
		return queryResult{}, err
	}
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
	}
	if strings.Contains(strings.ToLower(host), "api.z.ai") {
		headers["Authorization"] = "Bearer " + cred.Key
	} else {
		headers["Authorization"] = cred.Key
	}
	if org := strings.TrimSpace(cred.Extra["org"]); org != "" {
		headers["bigmodel-organization"] = org
	}
	if project := strings.TrimSpace(cred.Extra["project"]); project != "" {
		headers["bigmodel-project"] = project
	}

	var limits []any
	var lastErr error
	for _, q := range []string{"", "?type=1", "?type=2"} {
		res, herr := s.httpJSON(ctx, "GET", base+"/api/monitor/usage/quota/limit"+q, headers, "", env.timeoutMS)
		if herr != nil {
			lastErr = herr
			continue
		}
		if !res.OK {
			lastErr = apiError(res, "")
			continue
		}
		limits = sliceOf(mapOf(res.JSON["data"])["limits"])
		if len(limits) == 0 {
			limits = sliceOf(res.JSON["limits"])
		}
		if len(limits) > 0 {
			lastErr = nil
			break
		}
	}
	if len(limits) == 0 {
		if lastErr != nil {
			return queryResult{}, runErr(lastErr, cred)
		}
		return queryResult{}, errors.New("智谱额度接口不可用（控制台未返回 limits）")
	}
	items := parseGLMQuotaLimit(limits)
	if len(items) == 0 {
		return queryResult{}, errors.New("智谱额度接口不可用（没有可识别的窗口）")
	}

	warnings := []string{}
	ares, aerr := s.httpJSON(ctx, "GET", base+"/api/biz/account/query-customer-account-report", headers, "", env.timeoutMS)
	if aerr != nil {
		warnings = append(warnings, "账户余额查询失败："+reasonText(aerr, cred))
	} else if !ares.OK {
		warnings = append(warnings, "账户余额查询失败："+reasonText(apiError(ares, ""), cred))
	} else if acc := parseGLMAccountReport(ares.JSON); len(acc) > 0 {
		items = append(items, acc...)
	}
	return queryResult{Items: items, Warnings: warnings, Plan: "GLM Coding Plan"}, nil
}

func reasonText(err error, cred *credential) string {
	if err == nil {
		return ""
	}
	return redact(err.Error(), cred.Key, cred.Secret)
}

func glmPercent(given any, used, total *float64) *float64 {
	if g, ok := num(given); ok {
		g = math.Max(0, math.Min(100, roundTo(g, 2)))
		return &g
	}
	if used != nil && total != nil && *total > 0 {
		v := roundTo(*used / *total * 100, 2)
		return &v
	}
	return nil
}

// parseGLMQuotaLimit 解析智谱控制台返回的 limits（参数为数组本身，便于测试）。
func parseGLMQuotaLimit(limits []any) []Item {
	type entry struct {
		sortKey int
		item    Item
	}
	out := make([]entry, 0, len(limits))
	for _, raw := range limits {
		l := mapOf(raw)
		if l == nil {
			continue
		}
		kind := strings.ToUpper(strField(l, "type"))
		isTokens := kind == "TOKENS_LIMIT" || kind == "CREDIT_LIMIT"
		total, hasTotal := numField(l, "usage")
		used, hasUsed := numField(l, "currentValue")
		unitF, _ := numField(l, "unit")
		unit := int(unitF)
		planIdx := -1
		for i, pu := range glmPlanUnits {
			if pu == unit {
				planIdx = i
				break
			}
		}
		label := ""
		switch unit {
		case 3:
			label = "5 小时窗口"
		case 6:
			label = "每周窗口"
		case 5, 4:
			label = "MCP 每月额度"
		default:
			if !isTokens {
				label = strField(l, "type")
			}
		}
		if label == "" {
			label = fmt.Sprintf("窗口(unit=%s)", fmtNumOr(first(l, "unit"), "?"))
		}
		unitStr := "%"
		if isTokens {
			unitStr = "tokens"
		}
		percent := glmPercent(first(l, "percentage"), ptrIfOK(used, hasUsed), ptrIfOK(total, hasTotal))
		note := ""
		if percent != nil {
			note = fmt.Sprintf("已用 %s%%", fmtNum(*percent))
		}
		item := Item{
			ID:        fmt.Sprintf("glm-%s-%d", strOr(first(l, "unit"), strOr(first(l, "type"), "0")), len(out)),
			Label:     label,
			Kind:      "quota",
			Total:     ptrIfOK(total, hasTotal),
			Used:      ptrIfOK(used, hasUsed),
			Remaining: toOptNum(first(l, "remaining")),
			Unit:      unitStr,
			Percent:   percent,
			ResetsAt:  toEpoch(first(l, "nextResetTime")),
			Plan:      planIdx >= 0,
			Note:      note,
		}
		sk := len(glmPlanUnits)
		if planIdx >= 0 {
			sk = planIdx
		}
		out = append(out, entry{sortKey: sk, item: item})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].sortKey < out[j].sortKey })
	items := make([]Item, 0, len(out))
	for _, e := range out {
		items = append(items, e.item)
	}
	return items
}

func toOptNum(v any) *float64 {
	if f, ok := num(v); ok {
		return fp(f)
	}
	return nil
}

func parseGLMAccountReport(j map[string]any) []Item {
	d := mapOf(j["data"])
	if d == nil {
		d = j
	}
	avail, hasAvail := numField(d, "availableBalance")
	balance, hasBalance := numField(d, "balance")
	if !hasAvail && !hasBalance {
		return nil
	}
	value := balance
	if hasAvail {
		value = avail
	}
	return []Item{{
		ID:        "glm-balance",
		Label:     "账户余额",
		Kind:      "balance",
		Total:     fp(value),
		Remaining: fp(value),
		Unit:      "CNY",
		Note: fmt.Sprintf("充值 %s / 赠送 %s / 累计消费 %s",
			fmtNumOr(first(d, "rechargeAmount"), "—"),
			fmtNumOr(first(d, "giveAmount"), "—"),
			fmtNumOr(first(d, "totalSpendAmount"), "—")),
	}}
}

// ── MiniMax ────────────────────────────────────────────────────────────────

func runMiniMax(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	base := baseOf(cred.BaseURL, "https://api.minimaxi.com")
	res, err := s.httpJSON(ctx, "GET", base+"/v1/query/token_plan", bearerHeaders(cred.Key), "", env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	if !res.OK {
		return queryResult{}, runErr(apiError(res, ""), cred)
	}
	items, perr := parseMiniMaxTokenPlan(res.JSON)
	if perr != nil {
		return queryResult{}, perr
	}
	return queryResult{Items: items, Plan: "MiniMax Token Plan"}, nil
}

func parseMiniMaxTokenPlan(j map[string]any) ([]Item, error) {
	items := make([]Item, 0, 4)
	push := func(label string, used, total *float64, resetAt *time.Time, unit string) {
		remaining := (*float64)(nil)
		if used != nil && total != nil {
			v := roundTo(*total-*used, 6)
			remaining = &v
		}
		items = append(items, Item{
			ID:        fmt.Sprintf("minimax-%d", len(items)),
			Label:     label,
			Kind:      "quota",
			Used:      used,
			Total:     total,
			Remaining: remaining,
			Unit:      unit,
			Percent:   pctOf(used, total, nil),
			ResetsAt:  resetAt,
		})
	}

	var remains any
	if v := first(j, "model_remains", "token_plan"); v != nil {
		remains = v
	} else if data := mapOf(j["data"]); data != nil {
		remains = first(data, "model_remains", "token_plan")
	}
	for _, raw := range sliceOf(remains) {
		m := mapOf(raw)
		if m == nil {
			continue
		}
		total, hasTotal := numField(m, "total_count", "total", "quota")
		left, hasLeft := numField(m, "remaining_count", "remain", "remaining")
		used, hasUsed := numField(m, "used_count", "used")
		if !hasUsed && hasTotal && hasLeft {
			used, hasUsed = total-left, true
		}
		unit := strOr(first(m, "unit"), "tokens")
		label := strField(m, "model_name", "model")
		if label == "" {
			label = "Token Plan"
		}
		push(label, ptrIfOK(used, hasUsed), ptrIfOK(total, hasTotal),
			toEpoch(first(m, "end_time", "reset_time", "expire_time")), unit)
	}

	buckets := []struct {
		label string
		used  []string
		total []string
		reset []string
	}{
		{"5 小时窗口", []string{"hour_used", "hourUsed"}, []string{"hour_total", "hourTotal"}, []string{"hour_reset", "hourReset"}},
		{"每周窗口", []string{"week_used", "weekUsed"}, []string{"week_total", "weekTotal"}, []string{"week_reset", "weekReset"}},
	}
	for _, b := range buckets {
		if !hasAny(j, append(b.used, b.total...)...) {
			continue
		}
		u, hasU := numField(j, b.used...)
		t, hasT := numField(j, b.total...)
		push(b.label, ptrIfOK(u, hasU), ptrIfOK(t, hasT), toEpoch(first(j, b.reset...)), "tokens")
	}
	if len(items) == 0 {
		return nil, errors.New("响应里没有可识别的 Token Plan 字段（接口可能已变更）")
	}
	return items, nil
}

// ── 硅基流动控制台 ──────────────────────────────────────────────────────────

const (
	// 控制台同源反代：旧直连域名 walletd.siliconflow.cn 自 2026-12 起已无 DNS 记录。
	siliconflowWalletdBase = "https://cloud.siliconflow.cn/walletd-server"
	sfWalletScale          = 1e12
)

// siliconFlowBase 返回控制台反代基地址；若配置里残留旧的 walletd 域名，
// 自动迁移到控制台同源反代，避免继续解析一个已经下线的域名。
func siliconFlowBase(raw string) (base string, migrated bool) {
	b := baseOf(raw, siliconflowWalletdBase)
	u, err := url.Parse(b)
	if err == nil && strings.EqualFold(u.Hostname(), "walletd.siliconflow.cn") {
		return siliconflowWalletdBase, true
	}
	return b, false
}

func normalizeSiliconFlowToken(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'`)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(s), "cookie:") {
		s = strings.TrimSpace(s[len("cookie:"):])
	}
	if strings.Contains(s, "__SF_auth.session-token=") {
		idx := strings.Index(s, "__SF_auth.session-token=")
		s = s[idx+len("__SF_auth.session-token="):]
		if i := strings.IndexAny(s, ";,"); i >= 0 {
			s = s[:i]
		}
	}
	s = strings.TrimSpace(s)
	if unescaped, err := url.QueryUnescape(s); err == nil {
		s = unescaped
	}
	return strings.Trim(s, `"'`)
}

func runSiliconFlow(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	token := normalizeSiliconFlowToken(cred.Key)
	subject := strings.TrimSpace(cred.Extra["subjectId"])
	if subject == "" {
		subject = strings.TrimSpace(cred.Extra["subjectID"])
	}
	if token == "" {
		return queryResult{}, errors.New("未配置控制台会话令牌（__SF_auth.session-token）")
	}
	if subject == "" {
		return queryResult{}, errors.New("未配置账号 ID（x-subject-id）")
	}
	base, migrated := siliconFlowBase(cred.BaseURL)
	headers := map[string]string{
		"accept":       "*/*",
		"content-type": "application/json",
		"cookie":       "__SF_auth.session-token=" + token,
		"x-subject-id": subject,
		"user-agent":   chromeUA,
	}

	prof, err := s.httpJSON(ctx, "GET", base+"/api/v1/subject/profile", headers, "", env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	if !prof.OK {
		switch prof.Status {
		case 401, 403:
			return queryResult{}, fmt.Errorf("控制台会话令牌已失效（HTTP %d），请重新复制 __SF_auth.session-token", prof.Status)
		case 400:
			return queryResult{}, errors.New("请求被拒绝（HTTP 400），请检查账号 ID（x-subject-id）是否正确")
		}
		return queryResult{}, runErr(apiError(prof, ""), cred)
	}

	wallets, werr := s.httpJSON(ctx, "GET", base+"/api/v1/subject/wallets?pageSize=50&stage=3", headers, "", env.timeoutMS)
	warnings := []string{}
	if migrated {
		warnings = append(warnings, "旧的接入点 walletd.siliconflow.cn 已停用，已自动改用控制台同源反代 cloud.siliconflow.cn/walletd-server")
	}
	var items []Item
	var parseWarnings []string
	if werr == nil && wallets.OK {
		items, parseWarnings = parseSiliconFlowConsole(prof.JSON, wallets.JSON, env.now)
	} else {
		items, parseWarnings = parseSiliconFlowConsole(prof.JSON, nil, env.now)
		if werr != nil {
			warnings = append(warnings, "代金券查询失败："+reasonText(werr, cred))
		} else {
			warnings = append(warnings, "代金券查询失败："+reasonText(apiError(wallets, ""), cred))
		}
	}
	warnings = append(warnings, parseWarnings...)
	return queryResult{Items: items, Warnings: warnings}, nil
}

func sfYuanFromWallet(v any) (float64, bool) {
	n, ok := num(v)
	if !ok {
		return 0, false
	}
	return math.Round(n/sfWalletScale*1e8) / 1e8, true
}

func sfCouponName(v any) string {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		if strings.HasPrefix(s, "{") {
			var m map[string]any
			if json.Unmarshal([]byte(s), &m) == nil {
				for _, k := range []string{"zh-cn", "zh-CN", "zh", "en"} {
					if name, ok := m[k].(string); ok && strings.TrimSpace(name) != "" {
						return strings.TrimSpace(name)
					}
				}
				for _, name := range m {
					if s, ok := name.(string); ok && strings.TrimSpace(s) != "" {
						return strings.TrimSpace(s)
					}
				}
			}
		}
		return s
	default:
		return ""
	}
}

func sfDay(t time.Time) string { return t.In(time.Local).Format("2006-01-02") }

// parseSiliconFlowConsole 合并现金余额与代金券（walletsJson 可为 nil）。
func parseSiliconFlowConsole(profileJSON, walletsJSON map[string]any, now time.Time) ([]Item, []string) {
	fi := mapOf(mapOf(profileJSON["data"])["financialInfo"])
	if fi == nil {
		fi = mapOf(profileJSON["data"])
	}
	cash, _ := numField(fi, "balance")
	used, hasUsed := numField(fi, "used")
	recharged, hasRecharged := numField(fi, "recharged")
	creditLine, _ := numField(fi, "lineOfCredit")
	creditLeft, _ := numField(fi, "remainingCreditLine")

	type coupon struct {
		id        string
		label     string
		amount    float64
		cap       float64
		hasCap    bool
		used      float64
		hasUsed   bool
		expiresAt *time.Time
	}
	coupons := make([]coupon, 0)
	skipped := 0
	for _, raw := range sliceOf(mapOf(walletsJSON["data"])["wallets"]) {
		w := mapOf(raw)
		if w == nil {
			continue
		}
		amount, ok := sfYuanFromWallet(w["balance"])
		expiresAt := toEpoch(w["expiresAt"])
		if !ok || amount <= 0 || (expiresAt != nil && expiresAt.Before(now)) {
			skipped++
			continue
		}
		capV, hasCap := sfYuanFromWallet(w["cap"])
		usedV, hasUsedV := sfYuanFromWallet(w["used"])
		id := fmt.Sprintf("coupon-%s", strOr(first(w, "walletId"), fmtNum(float64(len(coupons)+1))))
		coupons = append(coupons, coupon{
			id: id, label: sfCouponName(first(w, "name")), amount: amount,
			cap: capV, hasCap: hasCap, used: usedV, hasUsed: hasUsedV, expiresAt: expiresAt,
		})
	}
	sort.SliceStable(coupons, func(i, j int) bool {
		a, b := coupons[i].expiresAt, coupons[j].expiresAt
		if a == nil {
			return false
		}
		if b == nil {
			return true
		}
		return a.Before(*b)
	})
	couponSum := 0.0
	for _, c := range coupons {
		couponSum += c.amount
	}
	couponSum = math.Round(couponSum*1e8) / 1e8
	available := math.Round((cash+couponSum)*1e8) / 1e8

	parts := []string{fmt.Sprintf("现金 ¥%.2f", cash)}
	if len(coupons) > 0 {
		parts = append(parts, fmt.Sprintf("代金券 ¥%.2f（%d 张）", couponSum, len(coupons)))
	}
	if hasRecharged && recharged > 0 {
		parts = append(parts, fmt.Sprintf("累计充值 ¥%.2f", recharged))
	}
	if creditLine > 0 {
		parts = append(parts, fmt.Sprintf("可透支额度剩 ¥%.2f", creditLeft))
	}

	items := []Item{{
		ID:        "balance",
		Label:     "可用余额",
		Kind:      "balance",
		Total:     fp(available),
		Remaining: fp(available),
		Used:      ptrIfOK(used, hasUsed),
		Unit:      "CNY",
		Note:      strings.Join(parts, " · "),
	}}
	for _, c := range coupons {
		bits := []string{"代金券"}
		if c.expiresAt != nil {
			bits = append(bits, "有效期至 "+sfDay(*c.expiresAt))
		}
		if c.hasCap {
			note := fmt.Sprintf("面额 ¥%.2f", c.cap)
			if c.hasUsed {
				note += fmt.Sprintf(" · 已用 ¥%.2f", c.used)
			}
			bits = append(bits, note)
		}
		label := c.label
		if label == "" {
			label = "代金券"
		}
		item := Item{
			ID:        c.id,
			Label:     label,
			Kind:      "balance",
			Voucher:   true,
			Remaining: fp(c.amount),
			Unit:      "CNY",
			ResetsAt:  c.expiresAt,
			Note:      strings.Join(bits, " · "),
		}
		if c.hasCap {
			item.Total = fp(c.cap)
		}
		if c.hasUsed {
			item.Used = fp(c.used)
		}
		items = append(items, item)
	}
	warnings := []string{}
	if skipped > 0 {
		warnings = append(warnings, fmt.Sprintf("%d 张代金券已用完或过期，未计入", skipped))
	}
	return items, warnings
}

// runXiaomiMiMoPlan 查询小米 MiMo Token Plan 套餐积分（旧版 xiaomimimo-plan 移植）。
// 普通 API Key（sk-）查不了套餐，本地直接拦截，避免一次无意义的 401。
func runXiaomiMiMoPlan(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	key := strings.TrimSpace(cred.Key)
	if strings.HasPrefix(key, "sk-") {
		return queryResult{}, errors.New("填的是普通 API Key（sk-…），查不了套餐余量；" +
			"套餐接口要用 Token Plan 控制台发的专属 Key（tp-…），账户余额请用「小米 MiMo 开放平台」卡片")
	}
	base := baseOf(cred.BaseURL, "https://token-plan-cn.xiaomimimo.com")
	res, err := s.httpJSON(ctx, "GET", base+"/v1/platform/token_plan", bearerHeaders(key), "", env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	if !res.OK {
		return queryResult{}, runErr(apiError(res, "（tp- Key 无效或套餐已失效：去 Token Plan 控制台核对专属 Base URL 与 Key）"), cred)
	}
	items, plan, perr := parseXiaomiMiMoTokenPlan(res.JSON)
	if perr != nil {
		return queryResult{}, perr
	}
	return queryResult{Items: items, Plan: plan}, nil
}

func parseXiaomiMiMoTokenPlan(j map[string]any) ([]Item, string, error) {
	q := mapOf(j["quota"])
	period := mapOf(j["period"])
	total, hasTotal := numField(q, "total_credits")
	used, hasUsed := numField(q, "used_credits")
	remaining, hasRemaining := numField(q, "remaining_credits")
	if !hasRemaining && hasTotal && hasUsed {
		remaining = math.Max(0, total-used)
		hasRemaining = true
	}
	item := Item{
		ID: "token-plan", Label: "套餐余量（积分）", Kind: "quota",
		Unit: "积分", Plan: true,
		Note: "total_credits 含官方补偿积分",
	}
	if hasTotal {
		item.Total = floatPtr(total)
	}
	if hasUsed {
		item.Used = floatPtr(used)
	}
	if hasRemaining {
		item.Remaining = floatPtr(remaining)
	}
	item.Percent = pctOf(item.Used, item.Total, nil)
	item.ResetsAt = mimoUTCTime(period["end_at"])
	plan := strings.TrimSpace(stringOf(j["plan_code"]))
	return []Item{item}, plan, nil
}

func floatPtr(v float64) *float64 { return &v }

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

func mimoUTCTime(v any) *time.Time {
	s := strings.TrimSpace(stringOf(v))
	if len(s) < 19 {
		return nil
	}
	t, err := time.Parse("2006-01-02 15:04:05", strings.Replace(s[:19], "T", " ", 1))
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}
