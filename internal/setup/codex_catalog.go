package setup

import (
	"encoding/json"
	"strconv"
	"strings"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/config"
)

// DefaultContextWindow is what a model entry advertises when the profile does
// not pin a context window (legacy: `modelContextWindows?.[alias] ||
// contextWindow || 128000`).
const DefaultContextWindow = 128000

// EmptyCodexCatalogJSON is the catalog handed to members without any usable
// alias: a syntactically valid ~/.codex/models.json with no models.
const EmptyCodexCatalogJSON = "{\n  \"models\": []\n}"

// CatalogEntry is one model of the Codex model catalog built from a member's
// reachable Responses(Codex) plans.
//
// Profile and Suffix are not part of the legacy {slug,target,contextWindow,
// multimodal} record; they are carried along so CodexHints can report which
// plan serves each alias.
type CatalogEntry struct {
	Slug          string // model slug advertised to Codex
	Target        string // upstream model the alias maps to
	ContextWindow int
	Multimodal    bool
	Profile       string // profile name serving this alias
	Suffix        string // profile suffix ("" when unsuffixed)
}

// CodexCatalog is the legacy buildCodexModelCatalog result.
type CodexCatalog struct {
	Entries      []CatalogEntry
	JSON         string // ~/.codex/models.json body
	DefaultModel string // first entry's slug, "" when there is none
}

// BuildCodexCatalog mirrors buildCodexModelCatalog: aliases of every
// Responses(Codex) plan the member may use, deduplicated by slug, with a
// fallback to the plan's allowedModels when no plan declares any alias.
func BuildCodexCatalog(cfg *config.Config, member auth.Member) CodexCatalog {
	catalog, _ := buildCodexCatalog(cfg, member)
	return catalog
}

// buildCodexCatalog also reports how many usable Responses plans the member
// has, so callers can tell "no plan at all" apart from "plan without models".
func buildCodexCatalog(cfg *config.Config, member auth.Member) (CodexCatalog, int) {
	entries := []CatalogEntry{}
	seen := map[string]bool{}
	accessible := 0

	add := func(slug, target string, contextWindow int, multimodal bool, profile *config.Profile) {
		slug = strings.TrimSpace(slug)
		if slug == "" || slug == "*" || seen[slug] {
			return
		}
		seen[slug] = true
		if contextWindow <= 0 {
			contextWindow = DefaultContextWindow
		}
		entry := CatalogEntry{
			Slug:          slug,
			Target:        strings.TrimSpace(target),
			ContextWindow: contextWindow,
			Multimodal:    multimodal,
		}
		if profile != nil {
			entry.Profile = profile.Name
			entry.Suffix = strings.TrimSpace(profile.Suffix)
		}
		entries = append(entries, entry)
	}

	if cfg != nil {
		for _, profile := range cfg.ProfilesByProtocol(config.ProtocolResponses) {
			if !canUseProfile(cfg, member, profile) {
				continue
			}
			accessible++
			aliases := mergedAliasKeys(profile)
			for _, alias := range aliases {
				alias = strings.TrimSpace(alias)
				// Alias admission is always on for Codex: every alias accepts
				// image input, so modelMultimodal only selects passthrough vs.
				// gateway-side transcription and never changes the catalog.
				add(alias, aliasTarget(profile, alias), aliasContextWindow(profile, alias), true, profile)
			}
			if len(aliases) == 0 {
				// 没有声明别名的方案退回 allowedModels，和旧版按方案逐个兜底一致。
				for _, model := range profile.AllowedModels {
					model = strings.TrimSpace(model)
					add(model, model, DefaultContextWindow, true, profile)
				}
			}
		}
	}

	catalog := CodexCatalog{Entries: entries, JSON: codexCatalogJSON(entries)}
	if len(entries) > 0 {
		catalog.DefaultModel = entries[0].Slug
	}
	return catalog, accessible
}

// aliasTarget resolves the upstream model for an alias, letting the peak
// override win exactly like the legacy `{...modelAliases, ...peakModelAliases}`.
func aliasTarget(profile *config.Profile, alias string) string {
	if target, ok := profile.PeakModelAliases[alias]; ok {
		return target
	}
	return profile.ModelAliases[alias]
}

func aliasContextWindow(profile *config.Profile, alias string) int {
	if window := profile.ModelContextWindows[alias]; window > 0 {
		return window
	}
	return DefaultContextWindow
}

func codexCatalogJSON(entries []CatalogEntry) string {
	if len(entries) == 0 {
		return EmptyCodexCatalogJSON
	}
	parts := make([]string, 0, len(entries))
	for index, entry := range entries {
		parts = append(parts, codexCatalogEntryJSON(entry, index))
	}
	return "{\n  \"models\": [\n" + strings.Join(parts, ",\n") + "\n  ]\n}"
}

// codexCatalogEntryJSON renders one Codex model entry. Note that the legacy
// generator interpolates the target into a JSON string literal without
// escaping (the target is a model name), while slug/display_name/modalities go
// through JSON.stringify; both behaviours are kept to stay byte-identical.
func codexCatalogEntryJSON(entry CatalogEntry, priority int) string {
	slug, _ := json.Marshal(entry.Slug)
	modalities, _ := json.Marshal(inputModalities(entry.Multimodal))
	contextWindow := entry.ContextWindow
	if contextWindow <= 0 {
		contextWindow = DefaultContextWindow
	}
	cw := strconv.Itoa(contextWindow)
	prio := strconv.Itoa(priority)
	var b strings.Builder
	b.WriteString("    {\n")
	b.WriteString("      \"slug\": " + string(slug) + ",\n")
	b.WriteString("      \"display_name\": " + string(slug) + ",\n")
	b.WriteString("      \"description\": \"CC-Team alias -> " + entry.Target + "\",\n")
	b.WriteString("      \"default_reasoning_level\": \"high\",\n")
	b.WriteString("      \"supported_reasoning_levels\": [\n")
	b.WriteString("        { \"effort\": \"low\", \"description\": \"Light reasoning\" },\n")
	b.WriteString("        { \"effort\": \"medium\", \"description\": \"Balanced reasoning\" },\n")
	b.WriteString("        { \"effort\": \"high\", \"description\": \"Enhanced reasoning\" },\n")
	b.WriteString("        { \"effort\": \"xhigh\", \"description\": \"Extra high reasoning\" },\n")
	b.WriteString("        { \"effort\": \"max\", \"description\": \"Maximum reasoning\" },\n")
	b.WriteString("        { \"effort\": \"ultra\", \"description\": \"Ultra reasoning\" }\n")
	b.WriteString("      ],\n")
	b.WriteString("      \"shell_type\": \"shell_command\",\n")
	b.WriteString("      \"visibility\": \"list\",\n")
	b.WriteString("      \"supported_in_api\": true,\n")
	b.WriteString("      \"priority\": " + prio + ",\n")
	b.WriteString("      \"base_instructions\": \"\",\n")
	b.WriteString("      \"supports_reasoning_summaries\": true,\n")
	b.WriteString("      \"default_reasoning_summary\": \"none\",\n")
	b.WriteString("      \"support_verbosity\": false,\n")
	b.WriteString("      \"apply_patch_tool_type\": \"freeform\",\n")
	b.WriteString("      \"truncation_policy\": { \"mode\": \"bytes\", \"limit\": 10000 },\n")
	b.WriteString("      \"context_window\": " + cw + ",\n")
	b.WriteString("      \"max_context_window\": " + cw + ",\n")
	b.WriteString("      \"effective_context_window_percent\": 95,\n")
	b.WriteString("      \"supports_parallel_tool_calls\": true,\n")
	b.WriteString("      \"experimental_supported_tools\": [],\n")
	b.WriteString("      \"input_modalities\": " + string(modalities) + "\n")
	b.WriteString("    }")
	return b.String()
}

func inputModalities(multimodal bool) []string {
	if !multimodal {
		return []string{"text"}
	}
	return []string{"text", "image"}
}
