// Package schedule resolves the active profile group for a protocol at a point
// in time. Precedence: manual override (until not expired) > first matching
// rule > base group. Rules are Beijing-time windows; a rule's Days refer to the
// day the window starts, so a cross-midnight window matches on the next day too.
package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

// Resolve returns the effective group name and its source ("override", "rule",
// "base"). A group that does not exist in scheduleGroups is ignored and
// resolution falls through, matching the legacy behaviour of degrading to the
// base group.
func Resolve(cfg *config.Config, protocol config.Protocol, at time.Time) (group, source string) {
	key := string(protocol)
	if ov := cfg.ScheduleOverride[key]; ov != nil && ov.Group != "" && overrideActive(ov.Until, at) {
		if groupExists(cfg, key, ov.Group) {
			return ov.Group, "override"
		}
	}
	for _, rule := range cfg.ScheduleRules[key] {
		if rule.Group == "" || !ruleMatches(rule, at) {
			continue
		}
		if groupExists(cfg, key, rule.Group) {
			return rule.Group, "rule"
		}
	}
	return BaseGroup(cfg, protocol), "base"
}

// BaseGroupName is the implicit group made of the protocol's default profile
// list (legacy "@base"). It always exists when the list is non-empty.
const BaseGroupName = "@base"

// BaseGroup returns the protocol's implicit base group name.
func BaseGroup(cfg *config.Config, protocol config.Protocol) string {
	return BaseGroupName
}

// BaseMembers returns the profiles that form the protocol's base group.
func BaseMembers(cfg *config.Config, protocol config.Protocol) []string {
	if protocol == config.ProtocolResponses {
		return cfg.ResponsesProfileGroup
	}
	return cfg.DefaultProfileGroup
}

// Groups returns all groups defined for a protocol.
func Groups(cfg *config.Config, protocol config.Protocol) map[string]*config.ScheduleGroup {
	return cfg.ScheduleGroups[string(protocol)]
}

// GroupMembers returns the member profiles of a group, or nil when unknown.
func GroupMembers(cfg *config.Config, protocol config.Protocol, group string) []string {
	if group == BaseGroupName {
		return BaseMembers(cfg, protocol)
	}
	g := cfg.ScheduleGroups[string(protocol)][group]
	if g == nil {
		return nil
	}
	return g.Members
}

// IsGroupHead reports whether suffix is the first member of the effective group.
func IsGroupHead(cfg *config.Config, protocol config.Protocol, group, suffix string) bool {
	members := GroupMembers(cfg, protocol, group)
	return len(members) > 0 && members[0] == suffix
}

func groupExists(cfg *config.Config, protocol, group string) bool {
	if group == BaseGroupName {
		return len(BaseMembers(cfg, protoFromString(protocol))) > 0
	}
	return cfg.ScheduleGroups[protocol][group] != nil
}

func protoFromString(protocol string) config.Protocol {
	if protocol == string(config.ProtocolResponses) {
		return config.ProtocolResponses
	}
	return config.ProtocolAnthropic
}

// overrideActive reports whether the override's Until timestamp is still in the
// future. Empty means active; unparsable values are treated as expired so a bad
// value cannot pin routing forever.
func overrideActive(until string, at time.Time) bool {
	until = strings.TrimSpace(until)
	if until == "" {
		return true
	}
	if ts, err := parseUntil(until); err == nil {
		return ts.After(at)
	}
	return false
}

func parseUntil(s string) (time.Time, error) {
	layouts := []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, s, biztime.Location); err == nil {
			return t, nil
		}
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		if ms > 1e12 {
			return time.UnixMilli(ms), nil
		}
		return time.Unix(ms, 0), nil
	}
	return time.Time{}, fmt.Errorf("invalid until %q", s)
}

// ruleMatches checks whether at falls inside a rule window. It evaluates the
// current and previous day so cross-midnight windows match after midnight.
func ruleMatches(rule config.ScheduleRule, at time.Time) bool {
	start, ok1 := biztime.ParseHHMM(rule.Start)
	end, ok2 := biztime.ParseHHMM(rule.End)
	if !ok1 || !ok2 || start == end {
		return false
	}
	for _, offset := range []int{0, -1} {
		day := biztime.DayStart(at).AddDate(0, 0, offset)
		if !dayMatches(rule.Days, biztime.ISOWeekday(day)) {
			continue
		}
		windowStart := day.Add(time.Duration(start) * time.Minute)
		windowEnd := day.Add(time.Duration(end) * time.Minute)
		if end <= start {
			windowEnd = windowEnd.AddDate(0, 0, 1)
		}
		if !at.Before(windowStart) && at.Before(windowEnd) {
			return true
		}
	}
	return false
}

func dayMatches(days []int, weekday int) bool {
	if len(days) == 0 {
		return false
	}
	for _, d := range days {
		if d == weekday {
			return true
		}
	}
	return false
}
