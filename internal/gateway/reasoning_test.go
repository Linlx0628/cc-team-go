package gateway

import "testing"

func TestResolveReasoningEffort(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"chat field", `{"model":"m","reasoning_effort":"XHigh"}`, "xhigh"},
		{"responses object", `{"model":"m","reasoning":{"effort":"high","summary":"auto"}}`, "high"},
		{"anthropic output config", `{"model":"m","output_config":{"effort":"max"}}`, "max"},
		{"top-level effort", `{"model":"m","effort":"medium"}`, "medium"},
		{"thinking budget", `{"model":"m","thinking":{"type":"enabled","budget_tokens":32000}}`, "budget:32000"},
		{"thinking adaptive", `{"model":"m","thinking":{"type":"adaptive"}}`, "adaptive"},
		{"disabled thinking", `{"model":"m","thinking":{"type":"disabled","budget_tokens":100}}`, ""},
		{"named wins over budget", `{"model":"m","thinking":{"type":"enabled","budget_tokens":100},"reasoning_effort":"high"}`, "high"},
		{"missing", `{"model":"m"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bi, err := parseBodyInfo([]byte(tc.body))
			if err != nil {
				t.Fatalf("parseBodyInfo: %v", err)
			}
			if bi.ReasoningEffort != tc.want {
				t.Fatalf("effort = %q, want %q", bi.ReasoningEffort, tc.want)
			}
		})
	}
}
