// Package biztime centralises the Beijing-time business clock.
//
// Contract (must not change): persisted daily buckets use Beijing date strings
// ("2006-01-02"), event timestamps stay UTC RFC3339, and "next day reset" is
// implemented by querying a new date — there is no midnight wipe.
package biztime

import "time"

// Location is fixed UTC+8. China has no DST, so a fixed zone is exact and
// avoids depending on the host tz database.
var Location = time.FixedZone("CST", 8*3600)

const (
	DateLayout = "2006-01-02"
	// QuarterHourMinutes is the bucket width used by hourly charts.
	QuarterHourMinutes = 15
)

// Now returns the current time in Beijing.
func Now() time.Time { return time.Now().In(Location) }

// In converts t to Beijing time.
func In(t time.Time) time.Time { return t.In(Location) }

// Date formats t as a Beijing business date.
func Date(t time.Time) string { return In(t).Format(DateLayout) }

// DayStart returns Beijing midnight of t's day.
func DayStart(t time.Time) time.Time {
	b := In(t)
	return time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, Location)
}

// NextDayStart returns the following Beijing midnight.
func NextDayStart(t time.Time) time.Time { return DayStart(t).AddDate(0, 0, 1) }

// WeekStart returns Monday 00:00 Beijing of t's week.
func WeekStart(t time.Time) time.Time {
	start := DayStart(t)
	weekday := int(start.Weekday())
	if weekday == 0 {
		weekday = 7 // Sunday -> ISO 7
	}
	return start.AddDate(0, 0, -(weekday - 1))
}

// NextWeekStart returns the following Monday 00:00 Beijing.
func NextWeekStart(t time.Time) time.Time { return WeekStart(t).AddDate(0, 0, 7) }

// MonthStart returns the first day 00:00 Beijing of t's month.
func MonthStart(t time.Time) time.Time {
	b := In(t)
	return time.Date(b.Year(), b.Month(), 1, 0, 0, 0, 0, Location)
}

// NextMonthStart returns the first day of the following month.
func NextMonthStart(t time.Time) time.Time { return MonthStart(t).AddDate(0, 1, 0) }

// ParseDate parses a Beijing date string.
func ParseDate(s string) (time.Time, error) {
	return time.ParseInLocation(DateLayout, s, Location)
}

// PeriodBounds resolves a business period name to [start,end).
// Supported: day, week, month (unknown values fall back to day).
func PeriodBounds(period string, at time.Time) (time.Time, time.Time) {
	switch period {
	case "week":
		return WeekStart(at), NextWeekStart(at)
	case "month":
		return MonthStart(at), NextMonthStart(at)
	default:
		return DayStart(at), NextDayStart(at)
	}
}

// MinutesOfDay returns minutes since Beijing midnight, 0..1439.
func MinutesOfDay(t time.Time) int {
	b := In(t)
	return b.Hour()*60 + b.Minute()
}

// ParseHHMM parses "HH:MM" into minutes since midnight.
func ParseHHMM(s string) (int, bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, false
	}
	hh := (int(s[0]-'0') * 10) + int(s[1]-'0')
	mm := (int(s[3]-'0') * 10) + int(s[4]-'0')
	if hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, false
	}
	return hh*60 + mm, true
}

// QuarterHourSlot returns the 0..95 quarter-hour slot of the Beijing day.
func QuarterHourSlot(t time.Time) int { return MinutesOfDay(t) / QuarterHourMinutes }

// ISOWeekday returns 1=Monday..7=Sunday.
func ISOWeekday(t time.Time) int {
	wd := int(In(t).Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}
