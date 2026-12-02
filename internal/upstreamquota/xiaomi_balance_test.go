package upstreamquota

import (
	"math"
	"testing"
)

func TestParseXiaomiMiMoBalance(t *testing.T) {
	items, err := parseXiaomiMiMoBalance(map[string]any{
		"balance_infos": []any{map[string]any{
			"currency":         "CNY",
			"total_available":  12.5,
			"cash_balance":     10.0,
			"gift_balance":     2.5,
			"frozen_balance":   1.0,
			"credit_available": 0.0,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	it := items[0]
	if it.Label != "总可用余额" || it.Unit != "CNY" {
		t.Fatalf("item = %+v", it)
	}
	if it.Total == nil || math.Abs(*it.Total-12.5) > 1e-9 {
		t.Fatalf("total = %v", it.Total)
	}
	if it.Note != "现金 ¥10.00 · 赠送 ¥2.50 · 冻结 ¥1.00" {
		t.Fatalf("note = %q", it.Note)
	}
}

func TestParseXiaomiMiMoBalanceMissing(t *testing.T) {
	if _, err := parseXiaomiMiMoBalance(map[string]any{}); err == nil {
		t.Fatal("want error")
	}
}
