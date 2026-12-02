package upstreamquota

// 小米 MiMo 开放平台账户余额。移植自旧版 lib/upstream-quota.mjs 的
// xiaomimimo（GET /v1/platform/balance，普通 API Key）。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"cc-team-go/internal/config"
)

const xiaomiMiMoAPIBase = "https://api.xiaomimimo.com"

func runXiaomiMiMoBalance(ctx context.Context, s *Service, d *def, pc *config.UpstreamProvider, cred *credential, env *queryEnv) (queryResult, error) {
	key := strings.TrimSpace(cred.Key)
	if key == "" {
		return queryResult{}, errors.New("未配置 API Key")
	}
	if strings.HasPrefix(key, "tp-") {
		return queryResult{}, errors.New("填的是 Token Plan 专属 Key（tp-…），查不了账户余额；余额用普通 API Key（sk-…），套餐余量去「小米 MiMo Token Plan」卡片")
	}
	base := baseOf(cred.BaseURL, xiaomiMiMoAPIBase)
	res, err := s.httpJSON(ctx, "GET", base+"/v1/platform/balance", bearerHeaders(key), "", env.timeoutMS)
	if err != nil {
		return queryResult{}, runErr(err, cred)
	}
	if !res.OK {
		hint := ""
		if res.Status == 401 {
			hint = "（余额接口要用普通 API Key sk-…，tp- 查不了余额）"
		}
		return queryResult{}, runErr(apiError(res, hint), cred)
	}
	items, perr := parseXiaomiMiMoBalance(res.JSON)
	if perr != nil {
		return queryResult{}, perr
	}
	return queryResult{Items: items}, nil
}

func parseXiaomiMiMoBalance(j map[string]any) ([]Item, error) {
	infos := sliceOf(j["balance_infos"])
	if len(infos) == 0 {
		return nil, errors.New("响应里没有 balance_infos（接口可能已改版，或 Key 没有财务权限）")
	}
	items := []Item{}
	for _, raw := range infos {
		b := mapOf(raw)
		if b == nil {
			continue
		}
		parts := []string{}
		add := func(label string, v float64, ok bool, format string) {
			if ok {
				parts = append(parts, fmt.Sprintf(format, label, v))
			}
		}
		cash, okCash := numField(b, "cash_balance")
		gift, okGift := numField(b, "gift_balance")
		credit, okCredit := numField(b, "credit_available")
		frozen, okFrozen := numField(b, "frozen_balance")
		add("现金", cash, okCash, "%s ¥%.2f")
		add("赠送", gift, okGift, "%s ¥%.2f")
		if okCredit && credit > 0 {
			parts = append(parts, fmt.Sprintf("可用授信 ¥%.2f", credit))
		}
		if okFrozen && frozen > 0 {
			parts = append(parts, fmt.Sprintf("冻结 ¥%.2f", frozen))
		}
		it := Item{
			ID:    "balance-" + strOr(b["currency"], "CNY"),
			Label: "总可用余额",
			Kind:  "balance",
			Unit:  strOr(b["currency"], "CNY"),
			Note:  strings.Join(parts, " · "),
		}
		if total, ok := numField(b, "total_available"); ok {
			it.Total = floatPtr(total)
			it.Remaining = floatPtr(total)
			it.Available = boolPtr(true)
		}
		items = append(items, it)
	}
	if len(items) == 0 {
		return nil, errors.New("响应里没有有效的 balance_infos")
	}
	return items, nil
}

func boolPtr(v bool) *bool { return &v }
