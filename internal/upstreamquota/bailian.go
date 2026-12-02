package upstreamquota

// 阿里云百炼（Model Studio）控制台额度查询。
//
// 百炼的两张卡（Token Plan / Coding Plan）的用量只存在控制台内部接口里：控制台网页用的
// zeldaEasy / zeldaHttp 网关只要一份「控制台令牌」（浏览器授权或 bl CLI 登录得到）就能读，
// 不需要 cookie / sec_token。服务器上无人值守时，如果填了 AccessKey，可用官方
// GenerateCLIAccessToken 接口自动换取一份令牌（需要 RAM 用户具备
// modelstudio:GenerateCLIAccessToken 权限）。
//
// 旧版实现在 token-monitor/lib/upstream-quota-cloud.mjs（parseAliyunCodingPlan /
// parseBailianPersonalUsage / bailianConsoleRequestShape / mintBailianConsoleToken），
// 本文件是它的 Go 移植；凭据解析顺序：provider.extra.consoleToken → 本机
// ~/.bailian/config.json（或 BAILIAN_CONFIG_DIR）→ AK/SK 换取（进程内缓存 30 分钟）。

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/config"
)

const (
	bailianDefaultRegion = "cn-beijing"
	bailianDefaultSite   = "domestic"
	bailianCSProduct     = "sfm_bailian"

	bailianCodingPlanCommodity = "sfm_codingplan_public_cn"

	modelStudioVersion    = "2026-02-10"
	modelStudioTokenPath  = "/modelstudio/cli/generateAccessToken"
	modelStudioTokenAct   = "GenerateCLIAccessToken"
	modelStudioDefaultEP  = "https://modelstudio.cn-beijing.aliyuncs.com"
	modelStudioIntlHost   = "modelstudio.ap-southeast-1.aliyuncs.com"
	bailianTokenCacheTTL  = 30 * time.Minute
	bailianGatewayTimeout = 10 * time.Second
)

// 控制台内部接口名（照抄官方 bl CLI）。
const (
	bailianAPICodingPlanV2 = "zeldaEasy.bailian-commerce.codingPlan.queryCodingPlanInstanceInfoV2"
	bailianAPICodingPlanV1 = "zeldaEasy.bailian-commerce.codingPlan.queryCodingPlanInstanceInfo"
	bailianAPIPersonalUse  = "zeldaHttp.apikeyMgr./tokenplan/personal/api/v2/usage"
	bailianAPIPersonalSub  = "zeldaHttp.apikeyMgr./tokenplan/personal/api/v2/subscription"
)

type bailianGateway struct {
	host, action, region, site string
}

func bailianGatewayFor(region, site string) bailianGateway {
	region = strings.TrimSpace(region)
	if region == "" {
		region = bailianDefaultRegion
	}
	if strings.TrimSpace(site) != "international" {
		site = bailianDefaultSite
	}
	switch region {
	case "ap-southeast-1":
		if site == "international" {
			return bailianGateway{host: "bailian-singapore-cs.alibabacloud.com", action: "IntlBroadScopeAspnGateway", region: region, site: site}
		}
		return bailianGateway{host: "modelstudio-cs.console.aliyun.com", action: "IntlBroadScopeAspnGateway", region: region, site: site}
	default:
		if site == "international" {
			return bailianGateway{host: "bailian-cs.console.alibabacloud.com", action: "BroadScopeAspnGateway", region: bailianDefaultRegion, site: site}
		}
		return bailianGateway{host: "bailian-cs.console.aliyun.com", action: "BroadScopeAspnGateway", region: bailianDefaultRegion, site: site}
	}
}

// rfc3986 编码：RFC3986 要求转义 !'()*，QueryEscape 不满足。
func rfc3986(s string) string {
	e := url.QueryEscape(s)
	e = strings.ReplaceAll(e, "+", "%20")
	return e
}

// acs3Signing 复刻阿里云 ACS3-HMAC-SHA256 签名（与旧版 aliyunAcs3Signing 等价）。
type acs3Signed struct {
	headers       map[string]string
	authorization string
}

func acs3Sign(method, host, path, action, version, body, ak, sk, extraContentType string, now time.Time) acs3Signed {
	method = strings.ToUpper(method)
	payloadHash := sha256Hex(body)
	xDate := now.UTC().Format("2006-01-02T15:04:05Z")
	nonce := randomHexStr(16)
	headers := map[string]string{
		"host":                  host,
		"x-acs-action":          action,
		"x-acs-content-sha256":  payloadHash,
		"x-acs-date":            xDate,
		"x-acs-signature-nonce": nonce,
		"x-acs-version":         version,
	}
	if extraContentType != "" {
		headers["content-type"] = extraContentType
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonicalHeaders strings.Builder
	for _, n := range names {
		canonicalHeaders.WriteString(n + ":" + strings.TrimSpace(headers[n]) + "\n")
	}
	signedHeaders := strings.Join(names, ";")
	canonicalURI := "/"
	if path != "" {
		segs := strings.Split(path, "/")
		for i, s := range segs {
			segs[i] = rfc3986(s)
		}
		canonicalURI = strings.Join(segs, "/")
		if canonicalURI == "" {
			canonicalURI = "/"
		}
	}
	canonicalRequest := strings.Join([]string{method, canonicalURI, "", canonicalHeaders.String(), signedHeaders, payloadHash}, "\n")
	stringToSign := "ACS3-HMAC-SHA256\n" + sha256Hex(canonicalRequest)
	mac := hmac.New(sha256.New, []byte(sk))
	mac.Write([]byte(stringToSign))
	signature := hex.EncodeToString(mac.Sum(nil))
	authorization := "ACS3-HMAC-SHA256 Credential=" + ak + ",SignedHeaders=" + signedHeaders + ",Signature=" + signature
	hs := map[string]string{
		"Host":                  host,
		"x-acs-action":          action,
		"x-acs-content-sha256":  payloadHash,
		"x-acs-date":            xDate,
		"x-acs-signature-nonce": nonce,
		"x-acs-version":         version,
		"Authorization":         authorization,
	}
	if extraContentType != "" {
		hs["Content-Type"] = extraContentType
	}
	return acs3Signed{headers: hs, authorization: authorization}
}

// bailianGatewayOverride 仅供测试：非空时覆盖控制台网关与 ModelStudio 的 scheme+host。
var bailianGatewayOverride string

var bailianTokenCache = struct {
	sync.Mutex
	token string
	at    time.Time
}{}

func cachedBailianToken(now time.Time) string {
	bailianTokenCache.Lock()
	defer bailianTokenCache.Unlock()
	if bailianTokenCache.token == "" {
		return ""
	}
	if now.Sub(bailianTokenCache.at) >= bailianTokenCacheTTL {
		return ""
	}
	return bailianTokenCache.token
}

func rememberBailianToken(token string, now time.Time) {
	bailianTokenCache.Lock()
	bailianTokenCache.token = token
	bailianTokenCache.at = now
	bailianTokenCache.Unlock()
}

func forgetBailianToken() {
	bailianTokenCache.Lock()
	bailianTokenCache.token = ""
	bailianTokenCache.at = time.Time{}
	bailianTokenCache.Unlock()
}

func modelStudioEndpoint(region string) string {
	if strings.Contains(strings.ToLower(region), "ap-southeast") || strings.Contains(strings.ToLower(region), "intl") || strings.Contains(strings.ToLower(region), "international") {
		return "https://" + modelStudioIntlHost
	}
	return modelStudioDefaultEP
}

// mintBailianConsoleToken 调用 GenerateCLIAccessToken 换一份控制台令牌。
func mintBailianConsoleToken(ctx context.Context, s *Service, ak, sk, region string, timeoutMS int) (string, error) {
	if ak == "" || sk == "" {
		return "", errors.New("缺少 AccessKey ID / Secret，无法自动换取控制台令牌")
	}
	base := modelStudioEndpoint(region)
	if bailianGatewayOverride != "" {
		base = strings.TrimRight(bailianGatewayOverride, "/")
	}
	host := strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://")
	signed := acs3Sign(http.MethodPost, host, modelStudioTokenPath, modelStudioTokenAct, modelStudioVersion, "", ak, sk, "application/json", time.Now())
	res, err := s.httpJSON(ctx, http.MethodPost, base+modelStudioTokenPath, signed.headers, "", timeoutMS)
	if err != nil {
		return "", err
	}
	if !res.OK {
		var detail map[string]any
		_ = json.Unmarshal([]byte(res.Body), &detail)
		j := res.JSON
		code := strField(j, "Code")
		msg := strField(j, "Message")
		action := modelStudioTokenAct
		if d, ok := j["AccessDeniedDetail"].(map[string]any); ok {
			if v := strField(d, "AuthAction"); v != "" {
				action = v
			}
		}
		hint := ""
		lower := strings.ToLower(code + " " + msg)
		if strings.Contains(lower, "accessdenied") || strings.Contains(lower, "forbidden") || strings.Contains(lower, "implicitdeny") || strings.Contains(lower, "nopermission") {
			hint = fmt.Sprintf("：这个 RAM 用户缺少 %s 权限（在 RAM 控制台给它加 modelstudio:GenerateCLIAccessToken，或用阿里云账号的 AK/SK）", action)
		}
		_ = detail
		return "", fmt.Errorf("换取控制台令牌失败 HTTP %d%s%s%s", res.Status, codeOrSpace(code), msgOrSpace(msg), hint)
	}
	token := strField(res.JSON, "cliAccessToken")
	if token == "" {
		return "", errors.New("换取控制台令牌的响应里没有 cliAccessToken（接口可能已变更）")
	}
	return token, nil
}

func codeOrSpace(v string) string {
	if v == "" {
		return ""
	}
	return " " + v
}

func msgOrSpace(v string) string {
	if v == "" {
		return ""
	}
	return "：" + v
}

// bailianLocalAuth 从本机 bl CLI 登录态读令牌（~/.bailian/config.json）。
func bailianLocalAuth() (token, region, site string) {
	dir := strings.TrimSpace(os.Getenv("BAILIAN_CONFIG_DIR"))
	file := ""
	if dir != "" {
		file = filepath.Join(dir, "config.json")
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", ""
		}
		file = filepath.Join(home, ".bailian", "config.json")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", "", ""
	}
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) != nil {
		return "", "", ""
	}
	token = strField(parsed, "access_token")
	if token == "" {
		token = strField(parsed, "accessToken")
	}
	return token, strField(parsed, "console_region"), strField(parsed, "console_site")
}

// resolveBailianToken 按旧版顺序解析令牌：provider extra → 本机 CLI → 缓存 → AK/SK 换取。
func resolveBailianToken(ctx context.Context, s *Service, cred *credential, region, site string, timeoutMS int) (token, outRegion, outSite string, minted bool, warnings []string, err error) {
	outRegion, outSite = region, site
	token = strings.TrimSpace(cred.Extra["consoleToken"])
	if token == "" {
		localToken, localRegion, localSite := bailianLocalAuth()
		token = localToken
		if outRegion == "" {
			outRegion = localRegion
		}
		if outSite == "" {
			outSite = localSite
		}
	}
	if token == "" {
		token = cachedBailianToken(time.Now())
	}
	if token != "" {
		return token, outRegion, outSite, false, nil, nil
	}
	if cred.Key == "" || cred.Secret == "" {
		return "", outRegion, outSite, false, nil, errors.New("未配置「控制台令牌」：点「一键获取令牌」（需回环地址访问本面板），或跑一次 bl auth login 把 access_token 粘进「控制台令牌」；服务器上可填 AccessKey（需 modelstudio:GenerateCLIAccessToken 权限）让平台自动换取")
	}
	fresh, merr := mintBailianConsoleToken(ctx, s, cred.Key, cred.Secret, outRegion, timeoutMS)
	if merr != nil {
		return "", outRegion, outSite, false, nil, fmt.Errorf("没有控制台令牌、自动换取也失败：%w", merr)
	}
	rememberBailianToken(fresh, time.Now())
	return fresh, outRegion, outSite, true, []string{"百炼控制台令牌为空，已用 AccessKey 自动换取新令牌。"}, nil
}

func bailianConsoleHeaders(token string) map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + token,
		"Accept":        "*/*",
		"Content-Type":  "application/x-www-form-urlencoded",
	}
}

// callBailianConsole 调控制台 zelda 网关。
func callBailianConsole(ctx context.Context, s *Service, api string, data map[string]any, token, region, site string, timeoutMS int) (map[string]any, error) {
	g := bailianGatewayFor(region, site)
	params := map[string]any{
		"Api":  api,
		"V":    "1.0",
		"Data": map[string]any{},
	}
	dataInner := map[string]any{
		"cornerstoneParam": map[string]any{
			"protocol":       "V2",
			"console":        "ONE_CONSOLE",
			"productCode":    "p_efm",
			"switchUserType": 3,
			"consoleSite":    "BAILIAN_ALIYUN",
		},
	}
	for k, v := range data {
		dataInner[k] = v
	}
	params["Data"] = dataInner
	rawParams, _ := json.Marshal(params)
	body := url.Values{}
	body.Set("params", string(rawParams))
	body.Set("region", g.region)
	base := "https://" + g.host
	if bailianGatewayOverride != "" {
		base = strings.TrimRight(bailianGatewayOverride, "/")
	}
	endpoint := fmt.Sprintf("%s/cli/api.json?action=%s&product=%s&api=%s", base, url.QueryEscape(g.action), url.QueryEscape(bailianCSProduct), url.QueryEscape(api))
	res, err := s.httpJSON(ctx, http.MethodPost, endpoint, bailianConsoleHeaders(token), body.Encode(), timeoutMS)
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, fmt.Errorf("百炼控制台网关 HTTP %d：%s", res.Status, snippet(string(res.Body)))
	}
	inner, _ := res.JSON["data"].(map[string]any)
	if inner != nil && inner["success"] == false {
		code := strField(inner, "errorCode")
		if strings.Contains(code, "NotLogined") {
			return nil, errors.New("百炼控制台令牌已失效或被拒绝（NotLogined）：重新点「一键获取令牌」，或把新的 access_token 填到「控制台令牌」")
		}
		if strings.Contains(code, "Team.NotAuthorised") {
			return nil, errors.New("百炼控制台网关返回 Team.NotAuthorised：令牌被认了，但账号不在百炼控制台团队/业务空间里（AK/SK 自动换取常见：需把 RAM 子账号加进「业务空间 → 成员管理」）")
		}
		return nil, fmt.Errorf("百炼控制台网关返回错误 %s", code)
	}
	return res.JSON, nil
}

// unwrapBailianConsole 剥掉 {data:{DataV2:{data:{data:{...}}}}} 套娃。
func unwrapBailianConsole(j map[string]any) map[string]any {
	if j == nil {
		return map[string]any{}
	}
	data, _ := j["data"].(map[string]any)
	if data == nil {
		return j
	}
	if dv2, ok := data["DataV2"].(map[string]any); ok {
		if inner, ok := dv2["data"].(map[string]any); ok {
			if deeper, ok := inner["data"].(map[string]any); ok {
				return deeper
			}
			return inner
		}
		return dv2
	}
	if direct, ok := data["data"].(map[string]any); ok {
		return direct
	}
	return data
}

// runAliyunTokenPlan：个人版月额度（百分比）+ 订阅信息；席位团队版暂未迁移 OpenAPI。
func runAliyunTokenPlan(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	region := strings.TrimSpace(cred.Extra["consoleRegion"])
	site := strings.TrimSpace(cred.Extra["consoleSite"])
	token, region, site, minted, warnings, err := resolveBailianToken(ctx, s, cred, region, site, env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	res, err := callBailianConsole(ctx, s, bailianAPIPersonalUse, nil, token, region, site, env.timeoutMS)
	if err != nil && strings.Contains(err.Error(), "NotLogined") && cred.Key != "" && cred.Secret != "" {
		// 与 Coding Plan / Node 版一致：控制台令牌被吊销时清缓存，用 AK/SK 换一条新的重试一次。
		forgetBailianToken()
		if fresh, merr := mintBailianConsoleToken(ctx, s, cred.Key, cred.Secret, region, env.timeoutMS); merr == nil {
			rememberBailianToken(fresh, time.Now())
			token = fresh
			res, err = callBailianConsole(ctx, s, bailianAPIPersonalUse, nil, token, region, site, env.timeoutMS)
			if err == nil {
				warnings = append(warnings, "控制台令牌已失效，已用 AccessKey 自动换取新令牌。")
			}
		}
	}
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	parsed := parseBailianPersonalUsage(res, env.now)
	items := parsed.items
	// 订阅信息只是补充（套餐名/到期）；失败不影响额度。
	if sub, serr := callBailianConsole(ctx, s, bailianAPIPersonalSub, nil, token, region, site, env.timeoutMS); serr == nil {
		if plan := parseBailianPersonalSubscription(sub, env.now); plan != nil {
			for i := range items {
				items[i].Plan = true
			}
			parsed.warnings = append(parsed.warnings, fmt.Sprintf("订阅：%s，剩余 %d 天", plan.name, plan.remainingDays))
		}
	}
	if minted {
		warnings = append(warnings, "使用 AccessKey 自动换取的控制台令牌")
	}
	return queryResult{Items: items, Warnings: append(warnings, parsed.warnings...), Plan: "百炼 Token Plan"}, nil
}

type bailianPersonalParsed struct {
	items    []Item
	warnings []string
}

// parseBailianPersonalUsage：per1MonthPercentage 是 0–1 的比例。
func parseBailianPersonalUsage(j map[string]any, now time.Time) bailianPersonalParsed {
	r := unwrapBailianConsole(j)
	ratio, hasRatio := numOK(r["per1MonthPercentage"])
	var resetAt *time.Time
	if v, ok := epochOf(r["per1MonthResetTime"]); ok {
		resetAt = v
	}
	if !hasRatio && resetAt == nil {
		return bailianPersonalParsed{warnings: []string{"百炼控制台月额度接口没有返回 per1MonthPercentage（这个账号可能没有 Token Plan 月额度）"}}
	}
	var percent *float64
	if hasRatio {
		p := math.Max(0, math.Min(100, math.Round(ratio*10000)/100))
		percent = &p
	}
	note := ""
	if resetAt != nil {
		note = "重置 " + resetAt.In(time.FixedZone("CST", 8*3600)).Format("01-02")
	}
	if percent == nil {
		note = strings.TrimSpace(note + " 控制台没有给出月额度上限（可能不限量）")
	}
	return bailianPersonalParsed{
		items: []Item{{
			ID: "aliyun-tokenplan-month", Label: "套餐月额度", Kind: "quota",
			Percent: percent, Unit: "%", ResetsAt: resetAt, Note: note, Plan: true,
		}},
	}
}

type bailianPlanInfo struct {
	name          string
	remainingDays int
}

func parseBailianPersonalSubscription(j map[string]any, now time.Time) *bailianPlanInfo {
	r := unwrapBailianConsole(j)
	startAt, hasStart := epochOf(r["startTime"])
	endAt, hasEnd := epochOf(r["endTime"])
	days, hasDays := numOK(r["remainingDays"])
	if !hasStart && !hasEnd && !hasDays {
		return nil
	}
	_ = startAt
	name := strings.TrimSpace(strField(r, "specCode"))
	if name == "" {
		name = "百炼套餐"
	}
	d := 0
	if hasDays {
		d = int(math.Round(days))
	}
	_ = endAt
	return &bailianPlanInfo{name: name, remainingDays: d}
}

// runAliyunBailianPlan：Coding Plan 的 5 小时 / 每周 / 计费月三个窗口。
func runAliyunBailianPlan(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	region := strings.TrimSpace(cred.Extra["consoleRegion"])
	site := strings.TrimSpace(cred.Extra["consoleSite"])
	token, region, site, minted, warnings, err := resolveBailianToken(ctx, s, cred, region, site, env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	data := map[string]any{
		"queryCodingPlanInstanceInfoRequest": map[string]any{
			"commodityCode": bailianCodingPlanCommodity,
			"onlyLatestOne": true,
		},
	}
	call := func(api string) (map[string]any, error) {
		return callBailianConsole(ctx, s, api, data, token, region, site, env.timeoutMS)
	}
	res, err := call(bailianAPICodingPlanV2)
	if err != nil && strings.Contains(err.Error(), "没有这个服务") {
		res, err = call(bailianAPICodingPlanV1)
	}
	if err != nil {
		// 令牌失效：清缓存并用 AK/SK 重换一次（与旧版一致）。
		if strings.Contains(err.Error(), "NotLogined") && cred.Key != "" && cred.Secret != "" {
			forgetBailianToken()
			fresh, merr := mintBailianConsoleToken(ctx, s, cred.Key, cred.Secret, region, env.timeoutMS)
			if merr != nil {
				return queryResult{}, runErr(err, cred)
			}
			rememberBailianToken(fresh, time.Now())
			res, err = call(bailianAPICodingPlanV2)
			if err != nil {
				return queryResult{}, runErr(err, cred)
			}
			warnings = append(warnings, "控制台令牌已失效，已用 AccessKey 自动换取新令牌。")
		} else {
			return queryResult{}, runErr(err, cred)
		}
	}
	out := parseAliyunCodingPlan(res, env.now)
	if minted {
		warnings = append(warnings, "使用 AccessKey 自动换取的控制台令牌")
	}
	return queryResult{Items: out.items, Warnings: append(warnings, out.warnings...), Plan: out.planName}, nil
}

type bailianCodingParsed struct {
	items    []Item
	planName string
	warnings []string
}

func parseAliyunCodingPlan(j map[string]any, now time.Time) bailianCodingParsed {
	r := unwrapBailianConsole(j)
	var list []any
	if l, ok := r["codingPlanInstanceInfos"].([]any); ok {
		list = l
	}
	var inst map[string]any
	for _, v := range list {
		if m, ok := v.(map[string]any); ok {
			inst = m
			break
		}
	}
	if inst == nil {
		return bailianCodingParsed{warnings: []string{"这个账号没有百炼 Coding Plan 实例（接口没返回 codingPlanInstanceInfos）"}}
	}
	qi, _ := inst["codingPlanQuotaInfo"].(map[string]any)
	windows := []struct {
		prefix  string
		label   string
		rolling bool
	}{
		{"per5Hour", "5 小时窗口", true},
		{"perWeek", "每周窗口", false},
		{"perBillMonth", "计费月窗口", false},
	}
	var items []Item
	for _, w := range windows {
		total, hasTotal := numOK(qi[w.prefix+"TotalQuota"])
		used, hasUsed := numOK(qi[w.prefix+"UsedQuota"])
		reset, hasReset := epochOf(qi[w.prefix+"QuotaNextRefreshTime"])
		if !hasTotal && !hasUsed && !hasReset {
			continue
		}
		it := Item{ID: "aliyun-codingplan-" + strings.ToLower(w.prefix), Label: w.label, Kind: "quota", Unit: ""}
		if hasTotal {
			it.Total = fp(total)
		}
		if hasUsed {
			it.Used = fp(used)
		}
		if hasTotal && hasUsed {
			rem := math.Max(0, math.Round((total-used)*1e6)/1e6)
			it.Remaining = fp(rem)
			if total > 0 {
				p := math.Round(used/total*1000) / 10
				it.Percent = fp(p)
			}
		}
		if hasReset && !w.rolling && reset.After(now) {
			it.ResetsAt = reset
		}
		if w.rolling {
			it.Note = "滚动窗口：接口给的重置时间就是查询时刻，没有参考价值（不显示倒计时）"
		}
		items = append(items, it)
	}
	var warnings []string
	if len(items) == 0 {
		warnings = append(warnings, "接口没返回 Coding Plan 的窗口额度（有实例但没有用量字段）")
	}
	name := strings.TrimSpace(strField(inst, "instanceName"))
	if name == "" {
		name = strings.TrimSpace(strField(inst, "instanceType"))
	}
	return bailianCodingParsed{items: items, planName: name, warnings: warnings}
}

// numOK 读数字字段（兼容 string / float64 / json.Number）。
func numOK(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return 0, false
		}
		var f float64
		if _, err := fmt.Sscanf(s, "%g", &f); err == nil {
			return f, true
		}
	}
	return 0, false
}

// epochOf 把毫秒时间戳转成 time.Time。
func epochOf(v any) (*time.Time, bool) {
	n, ok := numOK(v)
	if !ok || n <= 0 {
		return nil, false
	}
	t := time.UnixMilli(int64(n))
	return &t, true
}

// randomHexStr 16 字节随机数的 hex（用作 signature nonce）。
func randomHexStr(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
