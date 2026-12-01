// Package setup builds the member-facing "one-click" installer scripts for
// Claude Code and Codex, plus the per-member hints shown next to them.
//
// It is a faithful port of the legacy Node generators
// token-monitor/lib/claude-setup-script.mjs and
// token-monitor/lib/codex-setup-script.mjs, kept in step with the semantics of
// server.mjs' /api/claude-setup/* and /api/codex-setup/* routes so the two
// implementations can be compared byte-for-byte.
package setup

import (
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/config"
)

// ProfileHint describes one plan (profile) a member can reach.
type ProfileHint struct {
	Name    string // profile name (config.profiles key)
	Suffix  string // non-empty when the plan exposes a suffix path
	InGroup bool   // reachable through the suffix-less group entry

	// AllowDirectConnect is the plan's config flag (allowDirectConnect). When
	// true, a points-billing member may be recommended this plan's /<suffix>
	// entry even if the plan is a group member (matches the gateway guard).
	AllowDirectConnect bool
}

// Hints describes which entry point a member should use for Claude Code.
type Hints struct {
	BasePath string        // "" or "/<suffix>"
	Aliases  []string      // model aliases usable through the recommendation
	Note     string        // legacy hints.note; informational only
	Profiles []ProfileHint // name/suffix/inGroup
}

// CodexHint is one model entry of the Codex model catalog, i.e. what the
// generated ~/.codex/models.json tells Codex it may select.
type CodexHint struct {
	Name    string // profile name the alias is served by
	Suffix  string // profile suffix ("" for an unsuffixed plan)
	Model   string // model slug advertised to Codex
	WireAPI string // always "responses"
}

// WireAPIResponses is the only wire protocol the Codex installer speaks.
const WireAPIResponses = "responses"

const (
	// noDirectEntryNote is the legacy hint shown when the member has plans but
	// none of them offers a suffix-less entry and none is reachable through a
	// group entry, i.e. there is no way to reach the gateway at all.
	noDirectEntryNote = "你的方案都在方案组里，组内方案不允许带后缀直连（防止绕开 failover）。请联系管理员把你加进默认方案组，或让管理员对该方案开启「允许成员直连」（仅点数计费成员可用）。"

	// noResponsesProfileNote mirrors the 404 text of /api/codex-setup/:vk.
	noResponsesProfileNote = "无效的虚拟 Key 或该 Key 未分配到 Responses(Codex) 方案"
)

// AnthropicHints mirrors the legacy buildAnthropicSetupHints: a member covered
// by the default/schedule group uses the suffix-less entry; otherwise the first
// accessible profile that is NOT in any group gets its suffix; if every
// accessible profile is in a group, BasePath="" and no note is returned (the
// suffix-less group entry is a working entry point for that member), matching
// the legacy generator rather than the summary in the port request.
//
// pointsMember reports whether the member is billed through the points budget
// (cfg.PointBudgets[key] with enabled=true). Points members may additionally be
// sent to a group plan's /<suffix> direct entry when that plan has
// allowDirectConnect; quota-pool members never qualify, mirroring the gateway
// group-suffix guard.
func AnthropicHints(cfg *config.Config, member auth.Member, pointsMember bool) Hints {
	hints := Hints{Aliases: []string{}, Profiles: []ProfileHint{}}
	if cfg == nil {
		return hints
	}
	groups := anthropicGroupNames(cfg)
	seen := map[string]bool{}
	coveredByGroupEntry := false

	for _, p := range cfg.ProfilesByProtocol(config.ProtocolAnthropic) {
		if !canUseProfile(cfg, member, p) {
			continue
		}
		for _, alias := range mergedAliasKeys(p) {
			alias = strings.TrimSpace(alias)
			if alias == "" || alias == "*" || seen[alias] {
				continue
			}
			seen[alias] = true
			hints.Aliases = append(hints.Aliases, alias)
		}
		inGroup := groups[p.Name]
		if inGroup {
			coveredByGroupEntry = true
		}
		hints.Profiles = append(hints.Profiles, ProfileHint{
			Name:               p.Name,
			Suffix:             strings.TrimSpace(p.Suffix),
			InGroup:            inGroup,
			AllowDirectConnect: p.AllowDirectConnect,
		})
	}

	if len(hints.Profiles) > 0 && !coveredByGroupEntry {
		direct := ""
		for _, ph := range hints.Profiles {
			// Group plans are direct candidates only when the plan opts in and
			// the member is on points billing (the same exemption the gateway
			// applies to the group-suffix guard).
			if ph.Suffix != "" && (!ph.InGroup || (ph.AllowDirectConnect && pointsMember)) {
				direct = ph.Suffix
				break
			}
		}
		if direct != "" {
			hints.BasePath = "/" + direct
		} else {
			hints.Note = noDirectEntryNote
		}
	}
	return hints
}

// CodexHints mirrors buildCodexModelCatalog for the responses protocol: one
// entry per alias exposed by the plans this member may use, in catalog order.
// The note is set only when the member has no usable Responses(Codex) plan at
// all (same wording as the legacy 404 body).
func CodexHints(cfg *config.Config, member auth.Member) (configs []CodexHint, note string) {
	catalog, accessible := buildCodexCatalog(cfg, member)
	configs = make([]CodexHint, 0, len(catalog.Entries))
	for _, entry := range catalog.Entries {
		configs = append(configs, CodexHint{
			Name:    entry.Profile,
			Suffix:  entry.Suffix,
			Model:   entry.Slug,
			WireAPI: WireAPIResponses,
		})
	}
	if len(configs) == 0 && accessible == 0 {
		note = noResponsesProfileNote
	}
	return configs, note
}

// anthropicGroupNames reproduces the legacy groupNames set: the default profile
// group plus every anthropic schedule group's members.
func anthropicGroupNames(cfg *config.Config) map[string]bool {
	out := map[string]bool{}
	for _, name := range cfg.DefaultProfileGroup {
		if name = strings.TrimSpace(name); name != "" {
			out[name] = true
		}
	}
	for _, group := range cfg.ScheduleGroups[string(config.ProtocolAnthropic)] {
		if group == nil || group.Protocol != config.ProtocolAnthropic {
			continue
		}
		for _, name := range group.Members {
			if name = strings.TrimSpace(name); name != "" {
				out[name] = true
			}
		}
	}
	return out
}

// canUseProfile mirrors the legacy canUseProfile used by the setup routes:
// supers bypass profile assignment, everyone else needs an enabled assignment
// on an enabled, unexpired account.
func canUseProfile(cfg *config.Config, member auth.Member, profile *config.Profile) bool {
	if cfg == nil || profile == nil || member.Key == "" {
		return false
	}
	if member.Disabled || memberExpired(member.Expires) {
		return false
	}
	if u := cfg.Users[member.Key]; u != nil && u.Disabled {
		return false
	}
	if pu, ok := profile.Users[member.Key]; ok {
		return pu != nil && !pu.Disabled
	}
	return member.Super
}

func memberExpired(expires string) bool {
	expires = strings.TrimSpace(expires)
	if expires == "" {
		return false
	}
	at, err := time.Parse(time.RFC3339, expires)
	if err != nil {
		return false
	}
	return at.Before(time.Now())
}

// mergedAliasKeys returns the deduplicated alias names of a profile: the
// modelAliases keys first, then the peak-only keys, each set sorted. The legacy
// generator relied on JS object insertion order (config file order); Go maps
// have no order, so sorting keeps the emitted catalog stable across runs.
func mergedAliasKeys(profile *config.Profile) []string {
	if profile == nil {
		return nil
	}
	out := make([]string, 0, len(profile.ModelAliases)+len(profile.PeakModelAliases))
	seen := map[string]bool{}
	for _, alias := range sortedKeys(profile.ModelAliases) {
		seen[alias] = true
		out = append(out, alias)
	}
	for _, alias := range sortedKeys(profile.PeakModelAliases) {
		if seen[alias] {
			continue
		}
		seen[alias] = true
		out = append(out, alias)
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
