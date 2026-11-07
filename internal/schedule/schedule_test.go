package schedule

import (
	"testing"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

func cfgWith() *config.Config {
	cfg := config.Default()
	cfg.DefaultProfileGroup = []string{"a1", "a2"}
	cfg.ResponsesProfileGroup = []string{"r1"}
	cfg.ScheduleGroups = map[string]map[string]*config.ScheduleGroup{
		"anthropic": {
			"night": {Protocol: config.ProtocolAnthropic, Members: []string{"n1"}},
			"day":   {Protocol: config.ProtocolAnthropic, Members: []string{"d1"}},
		},
		"responses": {},
	}
	return cfg
}

func bj(y int, m time.Month, d, hh, mm int) time.Time {
	return time.Date(y, m, d, hh, mm, 0, 0, biztime.Location)
}

func TestResolveBase(t *testing.T) {
	cfg := cfgWith()
	group, source := Resolve(cfg, config.ProtocolAnthropic, bj(2026, 11, 7, 12, 0))
	if group != BaseGroupName || source != "base" {
		t.Fatalf("base = %q %q", group, source)
	}
}

func TestResolveRule(t *testing.T) {
	cfg := cfgWith()
	// Monday 2026-11-09, window 09:00-12:00.
	cfg.ScheduleRules = map[string][]config.ScheduleRule{
		"anthropic": {{Days: []int{1}, Start: "09:00", End: "12:00", Group: "day"}},
	}
	if group, source := Resolve(cfg, config.ProtocolAnthropic, bj(2026, 11, 9, 10, 0)); group != "day" || source != "rule" {
		t.Fatalf("rule = %q %q", group, source)
	}
	if group, source := Resolve(cfg, config.ProtocolAnthropic, bj(2026, 11, 9, 12, 0)); group != BaseGroupName || source != "base" {
		t.Fatalf("after window = %q %q", group, source)
	}
	// Sunday must not match Monday rule.
	if group, _ := Resolve(cfg, config.ProtocolAnthropic, bj(2026, 11, 8, 10, 0)); group != BaseGroupName {
		t.Fatalf("wrong day = %q", group)
	}
}

func TestResolveCrossMidnightRule(t *testing.T) {
	cfg := cfgWith()
	cfg.ScheduleRules = map[string][]config.ScheduleRule{
		"anthropic": {{Days: []int{1}, Start: "22:00", End: "02:00", Group: "night"}},
	}
	if group, _ := Resolve(cfg, config.ProtocolAnthropic, bj(2026, 11, 9, 23, 0)); group != "night" {
		t.Fatalf("monday night = %q", group)
	}
	// Tuesday 01:00 belongs to Monday's window.
	if group, _ := Resolve(cfg, config.ProtocolAnthropic, bj(2026, 11, 10, 1, 0)); group != "night" {
		t.Fatalf("tuesday early = %q", group)
	}
	if group, _ := Resolve(cfg, config.ProtocolAnthropic, bj(2026, 11, 10, 2, 0)); group != BaseGroupName {
		t.Fatalf("tuesday after = %q", group)
	}
}

func TestResolveOverride(t *testing.T) {
	cfg := cfgWith()
	future := bj(2026, 11, 8, 0, 0).Format(time.RFC3339)
	cfg.ScheduleOverride = map[string]*config.ScheduleOverride{
		"anthropic": {Protocol: "anthropic", Group: "night", Until: future},
	}
	if group, source := Resolve(cfg, config.ProtocolAnthropic, bj(2026, 11, 7, 12, 0)); group != "night" || source != "override" {
		t.Fatalf("override = %q %q", group, source)
	}
	// Expired override falls through to base.
	if group, source := Resolve(cfg, config.ProtocolAnthropic, bj(2026, 11, 9, 12, 0)); group != BaseGroupName || source != "base" {
		t.Fatalf("expired = %q %q", group, source)
	}
	// Unknown group is ignored.
	cfg.ScheduleOverride["anthropic"].Group = "missing"
	if group, source := Resolve(cfg, config.ProtocolAnthropic, bj(2026, 11, 7, 12, 0)); group != BaseGroupName || source != "base" {
		t.Fatalf("missing group = %q %q", group, source)
	}
}

func TestGroupHelpers(t *testing.T) {
	cfg := cfgWith()
	if !IsGroupHead(cfg, config.ProtocolAnthropic, BaseGroupName, "a1") {
		t.Fatal("a1 should be head")
	}
	if IsGroupHead(cfg, config.ProtocolAnthropic, BaseGroupName, "a2") {
		t.Fatal("a2 should not be head")
	}
	if members := GroupMembers(cfg, config.ProtocolAnthropic, BaseGroupName); len(members) != 2 {
		t.Fatalf("members = %v", members)
	}
	if members := GroupMembers(cfg, config.ProtocolAnthropic, "nope"); members != nil {
		t.Fatalf("unknown members = %v", members)
	}
}
