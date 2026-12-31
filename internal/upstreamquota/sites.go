package upstreamquota

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// ── 站点实例 ───────────────────────────────────────────────────────────────
//
// Sub2API / NewAPI 是「站点型」平台：一个平台可以配多个站点，每个站点一张卡片。
// 配置来源是 config.UpstreamQuotaConfig.Sites[]，卡片 id = "类型:站点key"，
// providers[类型] 里不再承载这类平台的凭据（旧配置迁移由调用方/设置页完成）。

// siteProvider 把站点配置适配成查询层认识的 UpstreamProvider 形状。
func siteProvider(site *config.UpstreamSite) *config.UpstreamProvider {
	if site == nil {
		return &config.UpstreamProvider{}
	}
	return &config.UpstreamProvider{
		Enabled:       site.Enabled,
		KeySource:     site.KeySource,
		APIKey:        site.APIKey,
		ProfileSuffix: site.ProfileSuffix,
		MemberKey:     site.MemberKey,
		BaseURL:       site.BaseURL,
		Label:         site.Label,
		Extra:         site.Extra,
	}
}

// profileForSite 按 suffix 找方案；旧版还允许直接写方案名，这里保持兼容。
func profileForSite(cfg *config.Config, key string) *config.Profile {
	key = strings.TrimSpace(key)
	if cfg == nil || key == "" {
		return nil
	}
	if p, ok := cfg.ProfileBySuffix(key); ok && p != nil {
		return p
	}
	for _, name := range cfg.ProfileNames() {
		if p := cfg.Profiles[name]; p != nil && strings.TrimSpace(p.Name) == key {
			return p
		}
	}
	return nil
}

// siteInstances 按平台定义顺序展开配置里的站点；未知类型的站点直接忽略
// （Validate 会在保存时拦截，这里只保证快照不因脏数据崩掉）。
func (s *Service) siteInstances(uq *config.UpstreamQuotaConfig) []instance {
	if uq == nil || len(uq.Sites) == 0 {
		return nil
	}
	cfg := s.config()
	out := make([]instance, 0, len(uq.Sites))
	for _, d := range orderedDefs {
		if !d.MultiInstance {
			continue
		}
		for _, site := range uq.Sites {
			if site == nil || strings.TrimSpace(site.Type) != d.ID {
				continue
			}
			out = append(out, s.siteInstance(cfg, d, site))
		}
	}
	return out
}

func (s *Service) siteInstance(cfg *config.Config, d *def, site *config.UpstreamSite) instance {
	pc := siteProvider(site)
	suffix := strings.TrimSpace(site.ProfileSuffix)
	prof := profileForSite(cfg, suffix)
	if d.SiteFromProfile && strings.TrimSpace(pc.BaseURL) == "" && prof != nil {
		if base := siteBaseFromUpstream(prof.Upstream); base != "" {
			pc.BaseURL = base
		}
	}

	// 卡片名：站点 label 优先（用户显式命名），其次旧版 ProfileOnly 的方案名，
	// 再退站点 key，最后平台名。
	name := strings.TrimSpace(site.Label)
	if name == "" && d.ProfileOnly && prof != nil {
		name = strings.TrimSpace(prof.Name)
	}
	if name == "" {
		name = strings.TrimSpace(site.Key)
	}
	if name == "" {
		name = d.Name
	}

	return instance{
		id:      d.ID + ":" + strings.TrimSpace(site.Key),
		def:     d,
		pc:      pc,
		site:    site,
		name:    name,
		enabled: site.Enabled,
	}
}

// ── Sub2API ────────────────────────────────────────────────────────────────

// sub2apiProbe 是一次「认证头 + 路径」的尝试。Sub2API 类站点有两套约定：
//   - 新版控制台 API：x-api-key: <key>  GET /api/v1/user/profile（如 fastaitoken），
//     响应里是账户余额 balance / total_recharged；
//   - 旧版网关 API：Authorization: Bearer <key>  GET /v1/usage，
//     响应里是 quota / rate_limits 窗口。
//
// 同一把 Key 两套都认的站点也有，所以按顺序探测，哪个先返回 2xx 就用哪个；
// 401/403/404 视为「这套不认」，换下一套，其它错误（网络、5xx）直接报出来。
type sub2apiProbe struct {
	path    string
	headers map[string]string
	parse   func(map[string]any, time.Time) ([]Item, error)
}

func sub2apiProbes(key string) []sub2apiProbe {
	return []sub2apiProbe{
		{
			path: "/api/v1/user/profile",
			headers: map[string]string{
				"x-api-key": key,
				"Accept":    "application/json",
			},
			parse: parseSub2ApiProfile,
		},
		{
			path:    "/v1/usage",
			headers: bearerHeaders(key),
			parse:   parseSub2ApiUsage,
		},
	}
}

func runSub2API(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	base := strings.TrimRight(strings.TrimSpace(cred.BaseURL), "/")
	if base == "" {
		return queryResult{}, errors.New("先在「方案」里选中转站方案，或在「接入点覆盖」里填站点地址")
	}

	// 每个 probe 一次超时，整体不能超过 env.timeoutMS，否则两套都试会把超时翻倍。
	per := env.timeoutMS / len(sub2apiProbes(""))
	if per < 1000 {
		per = env.timeoutMS
	}

	var lastRes *httpResult
	var lastErr error
	for _, p := range sub2apiProbes(cred.Key) {
		res, err := s.httpJSON(ctx, "GET", base+p.path, p.headers, "", per)
		if err != nil {
			// 网络层错误对两套路径都一样（同一个 host），不必再试。
			return queryResult{}, runErr(err, cred)
		}
		if res.OK {
			items, perr := p.parse(res.JSON, env.now)
			if perr != nil {
				return queryResult{}, perr
			}
			return queryResult{Items: items}, nil
		}
		lastRes, lastErr = res, nil
		// 只有「认证/路径不认」才值得换下一套；其它状态直接报。
		if res.Status != http.StatusUnauthorized && res.Status != http.StatusForbidden && res.Status != http.StatusNotFound {
			break
		}
	}
	if lastRes != nil {
		lastErr = apiError(lastRes, "")
	}
	return queryResult{}, runErr(lastErr, cred)
}

// parseSub2ApiProfile 解析新版控制台 GET /api/v1/user/profile 的响应：
//
//	{"code":0,"message":"success","data":{"balance":-0.05,"total_recharged":20,"status":"active",...}}
//
// 站点只给余额，不给总额，所以 Total 用累计充值额，Remaining 直接取 balance（可为负）。
func parseSub2ApiProfile(j map[string]any, now time.Time) ([]Item, error) {
	d := j
	if m := mapOf(j["data"]); m != nil {
		d = m
	}
	if d == nil {
		return nil, errors.New("profile 响应里没有 data（上游响应结构有变）")
	}

	balance, hasBal := num(firstVal(d["balance"], d["remaining"], d["available"]))
	recharged, hasRe := num(firstVal(d["total_recharged"], d["total_used"], d["used"]))
	if !hasBal && !hasRe {
		return nil, errors.New("profile 响应里既没有 balance 也没有 total_recharged（上游响应结构有变）")
	}

	var total *float64
	if hasRe {
		total = fp(recharged)
	}
	var rem *float64
	if hasBal {
		rem = fp(balance)
	} else if total != nil {
		rem = fp(*total)
	}
	// 站点不返回已用额，用「累计充值 − 当前余额」推算；余额为负说明已超额。
	var used *float64
	if total != nil && rem != nil {
		used = roundPtr(*total-*rem, 6)
	}

	noteBits := make([]string, 0, 3)
	if status := strField(d, "status"); status != "" {
		noteBits = append(noteBits, "状态 "+status)
	}
	if role := strField(d, "role"); role != "" {
		noteBits = append(noteBits, "角色 "+role)
	}
	if hasBal && balance < 0 {
		noteBits = append(noteBits, "余额为负，已超额")
	}
	if rpml, ok := num(d["rpm_limit"]); ok && rpml > 0 {
		noteBits = append(noteBits, fmt.Sprintf("RPM %d", int(rpml)))
	}
	if c, ok := num(d["concurrency"]); ok && c > 0 {
		noteBits = append(noteBits, fmt.Sprintf("并发 %d", int(c)))
	}

	items := []Item{{
		ID:        "sub2api-balance",
		Label:     "账户余额",
		Kind:      "balance",
		Used:      used,
		Total:     total,
		Remaining: rem,
		Unit:      "USD",
		ResetsAt:  toEpoch(d["expires_at"]),
		Note:      strings.Join(noteBits, " · "),
	}}
	return items, nil
}

// parseSub2ApiUsage 复刻旧版 parseSub2ApiUsage（lib/upstream-quota.mjs:1086-1148）。
// 响应有两种形态：unrestricted 给钱包/订阅余额，quota_limited 给 rate_limits 窗口。
func parseSub2ApiUsage(j map[string]any, now time.Time) ([]Item, error) {
	d := j
	if m := mapOf(j["data"]); m != nil {
		d = m
	}
	if d == nil {
		d = map[string]any{}
	}
	quota := mapOf(d["quota"])
	unit := strField(d, "unit", "currency")

	items := make([]Item, 0, 4)
	for i, raw := range sliceOf(d["rate_limits"]) {
		l := mapOf(raw)
		if l == nil {
			continue
		}
		total, hasTotal := num(firstVal(l["limit"], l["total"]))
		used, hasUsed := num(l["used"])
		remaining, hasRem := num(l["remaining"])
		if !hasTotal && !hasUsed && !hasRem {
			continue
		}

		window := strings.TrimSpace(strField(l, "window"))
		idPart := strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", firstVal(l["window"], i))))
		if idPart == "" {
			idPart = strconv.Itoa(i)
		}

		rem := ptrIfOK(remaining, hasRem)
		if rem == nil && hasTotal && hasUsed {
			rem = roundPtr(total-used, 6)
		}
		resets := toEpoch(firstVal(l["reset_at"], l["resetAt"]))
		if resets == nil {
			resets = relTo(firstVal(l["reset_after_seconds"], l["resetInSec"]), now)
		}
		var percent *float64
		if p, ok := num(l["percent"]); ok {
			percent = fp(p)
		}
		item := Item{
			ID:        "sub2api-" + idPart,
			Label:     sub2apiWindowLabel(window),
			Kind:      "quota",
			Used:      ptrIfOK(used, hasUsed),
			Total:     ptrIfOK(total, hasTotal),
			Remaining: rem,
			Percent:   pctOf(ptrIfOK(used, hasUsed), ptrIfOK(total, hasTotal), percent),
			Unit:      unit,
			ResetsAt:  resets,
			Note:      strField(l, "status"),
		}
		items = append(items, item)
	}

	remaining, hasRem := num(firstVal(d["remaining"], d["balance"], d["available"], quota["remaining"], quota["balance"]))
	used, hasUsed := num(firstVal(d["used"], d["usage"], d["consumed"], d["total_used"], quota["used"]))
	total, hasTotal := num(firstVal(d["total"], d["limit"], quota["total"]))
	if hasRem || hasUsed || hasTotal {
		var totalCalc *float64
		if hasTotal {
			totalCalc = fp(total)
		} else if hasRem && hasUsed {
			totalCalc = roundPtr(remaining+used, 6)
		}
		var rem *float64
		if hasRem {
			rem = fp(remaining)
		} else if totalCalc != nil && hasUsed {
			rem = roundPtr(*totalCalc-used, 6)
		}

		label := "账户余额"
		if totalCalc != nil {
			label = "剩余额度"
		}
		noteBits := make([]string, 0, 4)
		if mode := strField(d, "mode"); mode != "" {
			noteBits = append(noteBits, "模式 "+mode)
		}
		if status := strField(d, "status"); status != "" {
			noteBits = append(noteBits, "状态 "+status)
		}
		if valid, ok := boolField(d, "isValid"); ok && !valid {
			noteBits = append(noteBits, "Key 已停用")
		}
		balanceUnit := unit
		if balanceUnit == "" {
			balanceUnit = "USD"
		}
		item := Item{
			ID:        "sub2api-balance",
			Label:     label,
			Kind:      "balance",
			Used:      ptrIfOK(used, hasUsed),
			Total:     totalCalc,
			Remaining: rem,
			Unit:      balanceUnit,
			ResetsAt:  toEpoch(firstVal(d["expires_at"], d["expiresAt"], d["expired_at"], d["expiration"])),
			Note:      strings.Join(noteBits, " · "),
		}
		items = append([]Item{item}, items...)
	}

	if len(items) == 0 {
		return nil, errors.New("响应里既没有余额也没有 rate_limits（检查站点地址与 Key，或上游响应结构有变）")
	}
	return items, nil
}

func sub2apiWindowLabel(window string) string {
	switch strings.ToLower(strings.TrimSpace(window)) {
	case "5h":
		return "5 小时窗口"
	case "1d", "24h":
		return "1 天窗口"
	case "7d":
		return "7 天窗口"
	case "30d":
		return "30 天窗口"
	}
	if strings.TrimSpace(window) == "" {
		return "额度窗口"
	}
	return strings.ToUpper(strings.TrimSpace(window)) + " 窗口"
}

// ── NewAPI ─────────────────────────────────────────────────────────────────

func runNewAPI(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	base := strings.TrimRight(strings.TrimSpace(cred.BaseURL), "/")
	if base == "" {
		return queryResult{}, errors.New("先在「方案」里选中转站方案，或在「接入点覆盖」里填站点地址")
	}
	headers := map[string]string{
		"Authorization": cred.Key, // NewAPI 的系统访问令牌：裸值，不带 Bearer
		"Accept":        "application/json",
	}
	uid := strings.TrimSpace(cred.Extra["userId"])
	if uid != "" {
		headers["New-Api-User"] = uid
	}

	// /api/status 是公开接口：只用来取 quota_per_unit（及货币显示方式），失败不致命。
	var warnings []string
	var statusJSON map[string]any
	stRes, stErr := s.httpJSON(ctx, "GET", base+"/api/status", nil, "", env.timeoutMS)
	switch {
	case stErr != nil:
		warnings = append(warnings, fmt.Sprintf("/api/status 读不到（%v），按默认 500000 单位折算", stErr))
	case !stRes.OK:
		warnings = append(warnings, fmt.Sprintf("/api/status 读不到（HTTP %d），按默认 500000 单位折算", stRes.Status))
	default:
		statusJSON = stRes.JSON
	}

	res, err := s.httpJSON(ctx, "GET", base+"/api/user/self", headers, "", env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	if !res.OK {
		hint := ""
		if uid == "" {
			hint = "（没填用户 ID 时 NewAPI 可能拒绝，去控制台个人信息里取数字 ID）"
		}
		return queryResult{}, runErr(apiError(res, hint), cred)
	}
	items, perr := parseNewApiSelf(res.JSON, statusJSON, cred.Extra)
	if perr != nil {
		return queryResult{}, perr
	}
	return queryResult{Items: items, Warnings: warnings}, nil
}

// parseNewApiSelf 复刻旧版 parseNewApiSelf（lib/upstream-quota.mjs:1149-1215）。
func parseNewApiSelf(j map[string]any, status map[string]any, extra map[string]string) ([]Item, error) {
	if j == nil {
		j = map[string]any{}
	}
	if success, ok := boolField(j, "success"); ok && !success {
		msg := strField(j, "message")
		if msg == "" {
			msg = "NewAPI 返回 success:false"
		}
		return nil, errors.New(msg)
	}

	d := j
	if m := mapOf(j["data"]); m != nil {
		d = m
	}

	perUnit := 500000.0
	if v, ok := numField(status, "quota_per_unit"); ok && v != 0 {
		perUnit = v
	} else if v, ok := num(extra["quotaPerUnit"]); ok && v != 0 {
		perUnit = v
	}

	symbol := "$"
	if display, ok := boolField(status, "display_in_currency"); ok && !display {
		symbol = ""
	} else if s := strField(status, "custom_currency_symbol"); s != "" {
		symbol = s
	}

	rawQuota, hasQuota := num(d["quota"])
	rawUsed, hasUsed := num(d["used_quota"])
	if !hasQuota && !hasUsed {
		return nil, errors.New("响应里没有 quota / used_quota（系统访问令牌或用户 ID 可能不对）")
	}

	toMoney := func(v float64) *float64 {
		return roundPtr(v/perUnit, 6)
	}
	var remaining, used, total *float64
	if hasQuota {
		remaining = toMoney(rawQuota)
	}
	if hasUsed {
		used = toMoney(rawUsed)
	}
	if remaining != nil && used != nil {
		total = roundPtr(*remaining+*used, 6)
	}

	noteBits := make([]string, 0, 5)
	name := strField(d, "display_name")
	if name == "" {
		name = strField(d, "username")
	}
	if name != "" {
		noteBits = append(noteBits, "用户 "+name)
	}
	if group := strField(d, "group"); group != "" {
		noteBits = append(noteBits, "用户组 "+group)
	}
	if _, ok := d["request_count"]; ok {
		noteBits = append(noteBits, "累计请求 "+plainNum(d["request_count"]))
	}
	unitLabel := symbol
	if unitLabel == "" {
		unitLabel = "额度"
	}
	noteBits = append(noteBits, fmt.Sprintf("1 %s = %s 单位", unitLabel, plainNum(perUnit)))

	unit := symbol
	if unit == "" {
		unit = "USD"
	}
	return []Item{{
		ID:        "newapi-balance",
		Label:     "剩余额度",
		Kind:      "balance",
		Used:      used,
		Total:     total,
		Remaining: remaining,
		Unit:      unit,
		Note:      strings.Join(noteBits, " · "),
	}}, nil
}

// ── 小工具 ─────────────────────────────────────────────────────────────────

// firstVal 复刻旧版 firstOf：跳过 nil 与空字符串，但保留 0 / false。
func firstVal(vals ...any) any {
	for _, v := range vals {
		if v == nil {
			continue
		}
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
			continue
		}
		return v
	}
	return nil
}

// plainNum 把 JSON 数值/字符串写成人类可读的短文本（不补多余小数）。
func plainNum(v any) string {
	if f, ok := num(v); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}
