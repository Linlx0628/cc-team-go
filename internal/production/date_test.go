package production

import (
	"strings"
	"testing"

	"cc-team-go/internal/db"
)

func TestDayExprPerDialect(t *testing.T) {
	cases := map[string]string{
		"postgres": "AT TIME ZONE 'Asia/Shanghai'",
		"mysql":    "STR_TO_DATE",
		"sqlite":   "date(time, '+8 hours')",
	}
	for name, want := range cases {
		s := &Service{d: db.NewDialect(name)}
		if got := s.dayExpr(); !strings.Contains(got, want) {
			t.Fatalf("%s dayExpr=%q, want substring %q", name, got, want)
		}
	}
}
