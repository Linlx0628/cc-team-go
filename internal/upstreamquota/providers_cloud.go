package upstreamquota

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// ── 火山引擎方舟（V4 签名） ─────────────────────────────────────────────────

func runVolcengine(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	base, host, err := originOf(cred.BaseURL, "https://open.volcengineapi.com")
	if err != nil {
		return queryResult{}, err
	}
	const region = "cn-beijing"
	items := make([]Item, 0, 6)
	warnings := make([]string, 0, 3)

	plans := []struct {
		key, action, version string
	}{
		{"coding", "GetCodingPlanUsage", "2024-01-01"},
		{"agent", "GetAgentPlanAFPUsage", "2024-01-01"},
	}
	for _, p := range plans {
		root, err := volcCall(ctx, s, cred, base, host, region, "ark", p.action, p.version, env)
		if err != nil {
			warnings = append(warnings, p.action+" 查询失败："+reasonText(err, cred))
			continue
		}
		its, ws := parseVolcPlanWindows(root, p.key)
		items = append(items, its...)
		warnings = append(warnings, ws...)
	}

	root, err := volcCall(ctx, s, cred, base, host, region, "billing", "QueryBalanceAcct", "2022-01-01", env)
	if err != nil {
		warnings = append(warnings, "QueryBalanceAcct 查询失败："+reasonText(err, cred))
	} else if it := parseVolcBalance(root); it != nil {
		items = append(items, *it)
	}

	if len(items) == 0 {
		return queryResult{}, errors.New("火山方舟额度接口没有返回任何条目：" + strings.Join(warnings, "；"))
	}
	return queryResult{Items: items, Warnings: warnings, Plan: "火山方舟 Coding Plan"}, nil
}

func volcCall(ctx context.Context, s *Service, cred *credential, base, host, region, service, action, version string, env *queryEnv) (map[string]any, error) {
	body := "{}"
	pairs := [][2]string{{"Action", action}, {"Version", version}}
	query := volcCanonicalQuery(pairs)
	headers, err := volcSignHeaders(cred, host, region, service, query, body, env.now)
	if err != nil {
		return nil, err
	}
	res, herr := s.httpJSON(ctx, "POST", base+"/?"+query, headers, body, env.timeoutMS)
	if herr != nil {
		return nil, herr
	}
	if !res.OK {
		return nil, apiError(res, "")
	}
	if e := volcAPIError(res.JSON); e != nil {
		return nil, e
	}
	root := mapOf(res.JSON["Result"])
	if root == nil {
		root = res.JSON
	}
	return root, nil
}

func volcCanonicalQuery(pairs [][2]string) string {
	sorted := make([][2]string, len(pairs))
	copy(sorted, pairs)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i][0] != sorted[j][0] {
			return sorted[i][0] < sorted[j][0]
		}
		return sorted[i][1] < sorted[j][1]
	})
	parts := make([]string, 0, len(sorted))
	for _, kv := range sorted {
		parts = append(parts, percentEncode(kv[0])+"="+percentEncode(kv[1]))
	}
	return strings.Join(parts, "&")
}

func volcSignHeaders(cred *credential, host, region, service, canonicalQuery, body string, now time.Time) (map[string]string, error) {
	if cred.Key == "" || cred.Secret == "" {
		return nil, errors.New("未配置火山引擎 AccessKey / SecretKey")
	}
	u := now.UTC()
	xDate := u.Format("20060102T150405Z")
	shortDate := u.Format("20060102")
	payloadHash := sha256Hex(body)
	canonicalHeaders := "content-type:application/json\n" +
		"host:" + host + "\n" +
		"x-content-sha256:" + payloadHash + "\n" +
		"x-date:" + xDate + "\n"
	signedHeaders := "content-type;host;x-content-sha256;x-date"
	canonicalRequest := strings.Join([]string{
		"POST", "/", canonicalQuery, canonicalHeaders, signedHeaders, payloadHash,
	}, "\n")
	scope := shortDate + "/" + region + "/" + service + "/request"
	stringToSign := strings.Join([]string{
		"HMAC-SHA256", xDate, scope, sha256Hex(canonicalRequest),
	}, "\n")
	kDate := hmacSHA256(cred.Secret, shortDate)
	kRegion := hmacSHA256(string(kDate), region)
	kService := hmacSHA256(string(kRegion), service)
	kSigning := hmacSHA256(string(kService), "request")
	signature := hex.EncodeToString(hmacSHA256(string(kSigning), stringToSign))
	authorization := fmt.Sprintf("HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		cred.Key, scope, signedHeaders, signature)
	return map[string]string{
		"Content-Type":     "application/json",
		"Host":             host,
		"X-Date":           xDate,
		"X-Content-Sha256": payloadHash,
		"Authorization":    authorization,
	}, nil
}

func volcAPIError(j map[string]any) error {
	meta := mapOf(j["ResponseMetadata"])
	if meta == nil {
		return nil
	}
	em := mapOf(meta["Error"])
	if len(em) == 0 {
		return nil
	}
	code := strField(em, "Code", "code")
	msg := strField(em, "Message", "message")
	if code == "" && msg == "" {
		return errors.New("火山接口返回未知错误")
	}
	return fmt.Errorf("火山接口错误 %s：%s", code, msg)
}

func volcWindowLabel(level string) string {
	switch strings.ToLower(level) {
	case "session", "five", "5h", "5_hour":
		return "5 小时窗口"
	case "weekly", "week", "seven", "7d":
		return "每周窗口"
	case "monthly", "month":
		return "每月窗口"
	case "daily", "day":
		return "每日窗口"
	default:
		if level == "" {
			return "套餐窗口"
		}
		return level
	}
}

func parseVolcPlanWindows(root map[string]any, sourceKey string) ([]Item, []string) {
	items := make([]Item, 0, 4)
	warnings := make([]string, 0)

	for i, raw := range sliceOf(root["QuotaUsage"]) {
		u := mapOf(raw)
		if u == nil {
			continue
		}
		level := strings.ToLower(strField(u, "Level", "level"))
		capV, hasCap := numField(u, "Cap", "cap")
		percent, hasPercent := numField(u, "Percent", "percent")
		if hasPercent && hasCap && capV > 0 && capV != 100 {
			percent = percent / capV * 100
		}
		var percentPtr *float64
		if hasPercent {
			v := roundTo(mathClamp(percent, 0, 100), 2)
			percentPtr = &v
		}
		id := fmt.Sprintf("volc-%s-%s", sourceKey, level)
		if level == "" {
			id = fmt.Sprintf("volc-%s-%d", sourceKey, i)
		}
		note := ""
		if status := strField(root, "Status"); status != "" {
			note = "套餐状态 " + status
		}
		items = append(items, Item{
			ID:       id,
			Label:    volcWindowLabel(level),
			Kind:     "quota",
			Unit:     "%",
			Percent:  percentPtr,
			ResetsAt: toEpoch(first(u, "ResetTimestamp", "ResetTime", "resetTimestamp")),
			Note:     note,
		})
	}

	afp := []struct {
		key, label string
	}{
		{"AFPFiveHour", "5 小时窗口"},
		{"AFPWeekly", "每周窗口"},
		{"AFPMonthly", "每月窗口"},
		{"AFPDaily", "每日窗口"},
	}
	for _, a := range afp {
		v := mapOf(root[a.key])
		if v == nil {
			continue
		}
		quota, hasQuota := numField(v, "Quota")
		used, hasUsed := numField(v, "Used")
		if !hasQuota || quota == 0 {
			continue
		}
		remaining := quota
		if hasUsed {
			remaining = roundTo(quota-used, 6)
		}
		items = append(items, Item{
			ID:        fmt.Sprintf("volc-%s-%s", sourceKey, strings.ToLower(a.key)),
			Label:     a.label,
			Kind:      "quota",
			Used:      ptrIfOK(used, hasUsed),
			Total:     fp(quota),
			Remaining: fp(remaining),
			Unit:      "%",
			Percent:   pctOf(ptrIfOK(used, hasUsed), fp(quota), nil),
			ResetsAt:  toEpoch(first(v, "ResetTime", "ResetTimestamp")),
		})
	}

	for i, raw := range sliceOf(root["items"]) {
		entry := mapOf(raw)
		if entry == nil {
			continue
		}
		if errVal := first(entry, "error"); errVal != nil {
			warnings = append(warnings, fmt.Sprintf("套餐条目 %s 返回错误：%s",
				strOr(first(entry, "product", "edition"), fmtNum(float64(i))), snippet(fmt.Sprint(errVal))))
			continue
		}
		edition := strings.TrimSpace(strField(entry, "edition", "product"))
		for j, praw := range sliceOf(entry["periods"]) {
			p := mapOf(praw)
			if p == nil {
				continue
			}
			rawLabel := strField(p, "label")
			used, hasUsed := numField(p, "used")
			total, hasTotal := numField(p, "total")
			var remaining *float64
			if hasUsed && hasTotal {
				v := roundTo(total-used, 6)
				remaining = &v
			}
			pct := pctOf(ptrIfOK(used, hasUsed), ptrIfOK(total, hasTotal), toOptNum(first(p, "percent")))
			noteParts := make([]string, 0, 2)
			if edition != "" {
				noteParts = append(noteParts, edition)
			}
			if pct != nil {
				noteParts = append(noteParts, fmt.Sprintf("已用 %s%%", fmtNum(*pct)))
			}
			id := fmt.Sprintf("volc-%s-%d-%d", sourceKey, i, j)
			if rawLabel != "" {
				id = fmt.Sprintf("volc-%s-%s", sourceKey, strings.ToLower(rawLabel))
			}
			items = append(items, Item{
				ID:        id,
				Label:     volcWindowLabel(rawLabel),
				Kind:      "quota",
				Used:      ptrIfOK(used, hasUsed),
				Total:     ptrIfOK(total, hasTotal),
				Remaining: remaining,
				Unit:      "%",
				Percent:   pct,
				ResetsAt:  toEpoch(first(p, "reset_at", "resetAt")),
				Note:      strings.Join(noteParts, " · "),
			})
		}
	}
	return items, warnings
}

func parseVolcBalance(root map[string]any) *Item {
	avail, ok := numField(root, "AvailableBalance")
	if !ok {
		return nil
	}
	note := fmt.Sprintf("现金 %s / 信控 %s",
		fmtNumOr(first(root, "CashBalance"), "—"),
		fmtNumOr(first(root, "CreditLimit", "CreditAmount"), "—"))
	return &Item{
		ID: "volc-balance", Label: "账户可用余额", Kind: "balance",
		Total: fp(avail), Remaining: fp(avail), Unit: "CNY", Note: note,
	}
}

func mathClamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ── 阿里云（RPC HMAC-SHA1 签名） ───────────────────────────────────────────

func runAliyun(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	base, _, err := originOf(cred.BaseURL, "https://business.aliyuncs.com")
	if err != nil {
		return queryResult{}, err
	}
	params := map[string]string{
		"Format":           "JSON",
		"Version":          "2017-12-14",
		"AccessKeyId":      cred.Key,
		"SignatureMethod":  "HMAC-SHA1",
		"SignatureNonce":   randomNonce(),
		"SignatureVersion": "1.0",
		"Timestamp":        env.now.UTC().Format("2006-01-02T15:04:05Z"),
		"Action":           "QueryAccountBalance",
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, percentEncode(k)+"="+percentEncode(params[k]))
	}
	canonical := strings.Join(parts, "&")
	stringToSign := "GET&%2F&" + percentEncode(canonical)
	signature := base64.StdEncoding.EncodeToString(hmacSHA1(cred.Secret+"&", stringToSign))
	endpoint := base + "/?" + canonical + "&Signature=" + percentEncode(signature)

	res, herr := s.httpJSON(ctx, "GET", endpoint, nil, "", env.timeoutMS)
	if herr != nil {
		return queryResult{}, runErr(herr, cred)
	}
	if !res.OK {
		return queryResult{}, runErr(apiError(res, ""), cred)
	}
	if code := strField(res.JSON, "Code"); code != "" && code != "200" {
		return queryResult{}, fmt.Errorf("阿里云接口错误 %s：%s", code, strField(res.JSON, "Message"))
	}
	if success, ok := boolField(res.JSON, "Success"); ok && !success {
		return queryResult{}, fmt.Errorf("阿里云接口错误：%s", strField(res.JSON, "Message"))
	}
	return queryResult{Items: parseAliyunBalance(res.JSON)}, nil
}

func parseAliyunBalance(j map[string]any) []Item {
	d := mapOf(j["Data"])
	if d == nil {
		return nil
	}
	avail, hasAvail := numField(d, "AvailableAmount")
	cash, hasCash := numField(d, "AvailableCashAmount")
	credit, hasCredit := numField(d, "CreditAmount")
	if !hasAvail && !hasCash && !hasCredit {
		return nil
	}
	value := cash
	if hasAvail {
		value = avail
	}
	parts := make([]string, 0, 2)
	if hasCash {
		parts = append(parts, "现金 "+fmtNum(cash))
	}
	if hasCredit {
		parts = append(parts, "信控 "+fmtNum(credit))
	}
	return []Item{{
		ID: "aliyun-balance", Label: "账户可用余额", Kind: "balance",
		Total: fp(value), Remaining: fp(value), Unit: "CNY",
		Note: strings.Join(parts, " / "),
	}}
}

func randomNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// ── 腾讯云（TC3-HMAC-SHA256 签名） ─────────────────────────────────────────

func runTencent(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	base, _, err := originOf(cred.BaseURL, "https://billing.tencentcloudapi.com")
	if err != nil {
		return queryResult{}, err
	}
	const (
		host        = "billing.tencentcloudapi.com"
		service     = "billing"
		action      = "DescribeAccountBalance"
		version     = "2018-07-09"
		contentType = "application/json; charset=utf-8"
	)
	payload := `{"TempCredit":false}`
	ts := env.now.Unix()
	date := env.now.UTC().Format("2006-01-02")
	canonicalHeaders := "content-type:" + contentType + "\nhost:" + host + "\n"
	signedHeaders := "content-type;host"
	canonicalRequest := strings.Join([]string{
		"POST", "/", "", canonicalHeaders, signedHeaders, sha256Hex(payload),
	}, "\n")
	scope := date + "/" + service + "/tc3_request"
	stringToSign := strings.Join([]string{
		"TC3-HMAC-SHA256", fmt.Sprintf("%d", ts), scope, sha256Hex(canonicalRequest),
	}, "\n")
	kDate := hmacSHA256("TC3"+cred.Secret, date)
	kService := hmacSHA256(string(kDate), service)
	kSigning := hmacSHA256(string(kService), "tc3_request")
	signature := hex.EncodeToString(hmacSHA256(string(kSigning), stringToSign))
	authorization := fmt.Sprintf("TC3-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		cred.Key, scope, signedHeaders, signature)
	headers := map[string]string{
		"Authorization":  authorization,
		"Content-Type":   contentType,
		"Host":           host,
		"X-TC-Action":    action,
		"X-TC-Version":   version,
		"X-TC-Timestamp": fmt.Sprintf("%d", ts),
	}
	res, herr := s.httpJSON(ctx, "POST", base+"/", headers, payload, env.timeoutMS)
	if herr != nil {
		return queryResult{}, runErr(herr, cred)
	}
	if !res.OK {
		return queryResult{}, runErr(apiError(res, ""), cred)
	}
	resp := mapOf(res.JSON["Response"])
	if resp == nil {
		return queryResult{}, errors.New("腾讯云响应缺少 Response")
	}
	if em := mapOf(resp["Error"]); len(em) > 0 {
		return queryResult{}, fmt.Errorf("腾讯云接口错误 %s：%s", strField(em, "Code"), strField(em, "Message"))
	}
	items := parseTencentBalance(resp)
	if len(items) == 0 {
		return queryResult{}, errors.New("腾讯云响应里没有可识别的余额字段")
	}
	return queryResult{Items: items}, nil
}

func tencentYuan(v any) (float64, bool) {
	n, ok := num(v)
	if !ok {
		return 0, false
	}
	return roundTo(n/100, 2), true
}

func parseTencentBalance(resp map[string]any) []Item {
	real, hasReal := tencentYuan(resp["RealBalance"])
	balance, hasBalance := tencentYuan(resp["Balance"])
	cash, hasCash := tencentYuan(resp["CashAccountBalance"])
	present, hasPresent := tencentYuan(resp["PresentAccountBalance"])
	credit, hasCredit := tencentYuan(resp["CreditAmount"])
	value := balance
	if hasReal {
		value = real
	}
	if !hasReal && !hasBalance && !hasCash && !hasPresent && !hasCredit {
		return nil
	}
	parts := make([]string, 0, 3)
	if hasCash {
		parts = append(parts, "现金 "+fmtNum(cash))
	}
	if hasPresent {
		parts = append(parts, "赠送 "+fmtNum(present))
	}
	if hasCredit {
		parts = append(parts, "信用 "+fmtNum(credit))
	}
	return []Item{{
		ID: "tencent-balance", Label: "账户可用余额", Kind: "balance",
		Total: fp(value), Remaining: fp(value), Unit: "CNY",
		Note: strings.Join(parts, " / "),
	}}
}
