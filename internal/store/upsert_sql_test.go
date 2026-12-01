package store

import (
	"strings"
	"testing"
)

// PostgreSQL rejects unqualified target columns in ON CONFLICT DO UPDATE when
// EXCLUDED is referenced ("column reference ... is ambiguous"). The generated
// SQL must therefore qualify every target reference with the table name.
func TestUpsertSQLQualifiesTargetColumns(t *testing.T) {
	s, _ := newTestStore(t)
	for _, tc := range []struct {
		name string
		tbl  upsertTable
		want []string
	}{
		{
			name: "users",
			tbl:  s.usersTable(),
			want: []string{"users.name", "users.total_input", "users.total_requests", "users.last_active"},
		},
		{
			name: "usage_daily",
			tbl:  s.usageDailyTable(),
			want: []string{"usage_daily.input_tokens", "usage_daily.billing_weighted_tokens"},
		},
		{
			name: "usage_session",
			tbl:  s.usageSessionTable(),
			want: []string{"usage_session.first_seen", "usage_session.last_seen"},
		},
		{
			name: "point_usage",
			tbl:  s.pointUsageTable(),
			want: []string{"point_usage.billing_weighted_tokens", "point_usage.requests", "point_usage.updated_at"},
		},
	} {
		q := s.insertSQL(tc.tbl, 1)
		if strings.Contains(q, "{t}") {
			t.Fatalf("%s: unexpanded {t} token: %s", tc.name, q)
		}
		for _, want := range tc.want {
			if !strings.Contains(q, want) {
				t.Fatalf("%s: SQL missing %q: %s", tc.name, want, q)
			}
		}
	}
}
