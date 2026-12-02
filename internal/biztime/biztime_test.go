package biztime

import (
	"testing"
	"time"
)

func TestQuarterHourSlot(t *testing.T) {
	at := func(hh, mm int) time.Time {
		return time.Date(2026, 12, 2, hh, mm, 0, 0, Location)
	}
	cases := []struct {
		at   time.Time
		want int
	}{
		{at(0, 0), 0},
		{at(0, 14), 0},
		{at(0, 15), 1},
		{at(9, 44), 38},
		{at(9, 45), 39},
		{at(23, 59), 95},
	}
	for _, c := range cases {
		if got := QuarterHourSlot(c.at); got != c.want {
			t.Fatalf("QuarterHourSlot(%s) = %d, want %d", c.at.Format("15:04"), got, c.want)
		}
	}
}
