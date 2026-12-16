package setup

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/config"
)

const (
	keyAlice    = "jx-alice"
	keyBob      = "jx-bob"
	keyCarol    = "jx-carol"
	keyDave     = "jx-dave"
	keySuper    = "jx-super"
	keyDisabled = "jx-disabled"
	keyExpired  = "jx-expired"
	keyNobody   = "jx-nobody"
)

// fixtureConfig builds a config covering the shapes the setup routes care
// about: a direct (non-group) plan, a default-group plan, a schedule-group plan,
// a suffix-less plan outside every group, a per-profile disabled assignment and
// a Responses plan with/without aliases.
func fixtureConfig() *config.Config {
	past := "2020-01-01T00:00:00Z"
	future := "2099-01-01T00:00:00Z"
	return &config.Config{
		Profiles: map[string]*config.Profile{
			"cc-direct": {
				Name:         "cc-direct",
				Suffix:       "d1",
				Protocol:     config.ProtocolAnthropic,
				ModelAliases: map[string]string{"claude-direct": "up-direct", "claude-shared": "up-shared-a"},
				Users: map[string]*config.ProfileUser{
					keyAlice: {}, keyDave: {},
				},
			},
			"cc-group": {
				Name:             "cc-group",
				Suffix:           "g1",
				Protocol:         config.ProtocolAnthropic,
				ModelAliases:     map[string]string{"claude-group-model": "up-group", "claude-shared": "up-shared-b"},
				PeakModelAliases: map[string]string{"claude-peak": "up-peak"},
				Users: map[string]*config.ProfileUser{
					keyAlice: {}, keyBob: {},
				},
			},
			"cc-night": {
				Name:         "cc-night",
				Suffix:       "n1",
				Protocol:     config.ProtocolAnthropic,
				ModelAliases: map[string]string{"*": "up-wildcard", "claude-night": "up-night"},
				Users:        map[string]*config.ProfileUser{keyBob: {}},
			},
			"cc-nosuffix": {
				Name:         "cc-nosuffix",
				Suffix:       "",
				Protocol:     config.ProtocolAnthropic,
				ModelAliases: map[string]string{"claude-nosuffix": "up-nosuffix"},
				Users:        map[string]*config.ProfileUser{keyCarol: {}},
			},
			"cc-revoked": {
				Name:     "cc-revoked",
				Suffix:   "rv",
				Protocol: config.ProtocolAnthropic,
				Users:    map[string]*config.ProfileUser{keyBob: {Disabled: true}},
			},
			"rs-main": {
				Name:                "rs-main",
				Suffix:              "resp",
				Protocol:            config.ProtocolResponses,
				ModelAliases:        map[string]string{"gpt-main": "up-gpt"},
				ModelContextWindows: map[string]int{"gpt-main": 200000},
				Users:               map[string]*config.ProfileUser{keyAlice: {}},
			},
			"rs-fallback": {
				Name:          "rs-fallback",
				Suffix:        "resp2",
				Protocol:      config.ProtocolResponses,
				AllowedModels: []string{"gpt-a", "gpt-b"},
				Users:         map[string]*config.ProfileUser{keyCarol: {}},
			},
			"rs-nomodels": {
				Name:     "rs-nomodels",
				Suffix:   "resp3",
				Protocol: config.ProtocolResponses,
				Users:    map[string]*config.ProfileUser{keyDave: {}},
			},
			"rs-dup": {
				Name:         "rs-dup",
				Suffix:       "resp4",
				Protocol:     config.ProtocolResponses,
				ModelAliases: map[string]string{"gpt-main": "up-gpt-other"},
				Users:        map[string]*config.ProfileUser{keyAlice: {}},
			},
		},
		Users: map[string]*config.User{
			keyAlice:    {Username: "Alice"},
			keyBob:      {Username: "Bob"},
			keyCarol:    {Username: "Carol"},
			keyDave:     {Username: "Dave"},
			keySuper:    {Username: "Super", SuperUser: true},
			keyDisabled: {Username: "Disabled", Disabled: true},
			keyExpired:  {Username: "Expired", ExpiresAt: &past},
			keyNobody:   {Username: "Nobody", ExpiresAt: &future},
		},
		DefaultProfileGroup: []string{"cc-group"},
		ResponsesProfileGroup: []string{
			"rs-main",
		},
		ScheduleGroups: map[string]map[string]*config.ScheduleGroup{
			"anthropic": {
				"night": {Protocol: config.ProtocolAnthropic, Members: []string{"cc-night"}},
				"wrong": {Protocol: config.ProtocolResponses, Members: []string{"cc-direct"}},
			},
			"responses": {
				"rnight": {Protocol: config.ProtocolResponses, Members: []string{"rs-fallback"}},
			},
		},
	}
}

func anthropicMember(key string) auth.Member { return auth.Member{Key: key, Name: key} }

func TestAnthropicHints_GroupEntryWinsOverSuffix(t *testing.T) {
	// Alice reaches a non-group plan (cc-direct) AND the default-group plan, so
	// the suffix-less group entry is the documented recommendation.
	hints := AnthropicHints(fixtureConfig(), anthropicMember(keyAlice), false)
	if hints.BasePath != "" {
		t.Errorf("BasePath = %q, want the suffix-less group entry", hints.BasePath)
	}
	if hints.Note != "" {
		t.Errorf("Note = %q, want empty: the group entry is a working entry point", hints.Note)
	}
	wantAliases := []string{"claude-direct", "claude-shared", "claude-group-model", "claude-peak"}
	if !slices.Equal(hints.Aliases, wantAliases) {
		t.Errorf("Aliases = %v, want %v", hints.Aliases, wantAliases)
	}
	wantProfiles := []ProfileHint{
		{Name: "cc-direct", Suffix: "d1", InGroup: false},
		{Name: "cc-group", Suffix: "g1", InGroup: true},
	}
	if !slices.Equal(hints.Profiles, wantProfiles) {
		t.Errorf("Profiles = %v, want %v", hints.Profiles, wantProfiles)
	}
}

func TestAnthropicHints_AllPlansInGroups(t *testing.T) {
	// Bob only reaches group plans (default group + schedule group), including a
	// plan whose assignment he has disabled. The group entry covers him, so the
	// legacy generator returns no note here (see AnthropicHints doc comment).
	hints := AnthropicHints(fixtureConfig(), anthropicMember(keyBob), false)
	if hints.BasePath != "" || hints.Note != "" {
		t.Errorf("BasePath/Note = %q/%q, want the plain group entry", hints.BasePath, hints.Note)
	}
	if got := []string{"cc-group", "cc-night"}; !slices.Equal(profileNames(hints.Profiles), got) {
		t.Errorf("Profiles = %v, want %v (per-profile disabled plan excluded)", profileNames(hints.Profiles), got)
	}
	if !slices.Equal(hints.Aliases, []string{"claude-group-model", "claude-shared", "claude-peak", "claude-night"}) {
		t.Errorf("Aliases = %v", hints.Aliases)
	}
	if hints.Profiles[0].InGroup != true || hints.Profiles[1].InGroup != true {
		t.Errorf("group plans must be flagged inGroup: %v", hints.Profiles)
	}
}

func TestAnthropicHints_DirectSuffixEntry(t *testing.T) {
	// Dave reaches only cc-direct, which is outside every group → "/d1".
	hints := AnthropicHints(fixtureConfig(), anthropicMember(keyDave), false)
	if hints.BasePath != "/d1" {
		t.Errorf("BasePath = %q, want /d1", hints.BasePath)
	}
	if hints.Note != "" {
		t.Errorf("Note = %q, want empty", hints.Note)
	}
	if want := []ProfileHint{{Name: "cc-direct", Suffix: "d1", InGroup: false}}; !slices.Equal(hints.Profiles, want) {
		t.Errorf("Profiles = %v, want %v", hints.Profiles, want)
	}
	if !slices.Equal(hints.Aliases, []string{"claude-direct", "claude-shared"}) {
		t.Errorf("Aliases = %v", hints.Aliases)
	}
}

func TestAnthropicHints_NoteWhenNoEntryExists(t *testing.T) {
	// Carol reaches only cc-nosuffix: no suffix to dial and no group entry can
	// serve her, which is the only state that produces the legacy note.
	hints := AnthropicHints(fixtureConfig(), anthropicMember(keyCarol), false)
	if hints.BasePath != "" {
		t.Errorf("BasePath = %q, want empty", hints.BasePath)
	}
	if hints.Note != noDirectEntryNote {
		t.Errorf("Note = %q, want the legacy group note", hints.Note)
	}
	if !slices.Equal(hints.Aliases, []string{"claude-nosuffix"}) {
		t.Errorf("Aliases = %v", hints.Aliases)
	}
	if hints.Profiles[0].Suffix != "" || hints.Profiles[0].InGroup {
		t.Errorf("Profiles = %v", hints.Profiles)
	}
}

func TestAnthropicHints_SuperUserSeesEveryPlan(t *testing.T) {
	hints := AnthropicHints(fixtureConfig(), auth.Member{Key: keySuper, Super: true}, false)
	want := []string{"cc-direct", "cc-group", "cc-night", "cc-nosuffix", "cc-revoked"}
	if !slices.Equal(profileNames(hints.Profiles), want) {
		t.Errorf("Profiles = %v, want %v", profileNames(hints.Profiles), want)
	}
	if hints.BasePath != "" {
		t.Errorf("BasePath = %q, want the group entry (super covers the default group)", hints.BasePath)
	}
	for _, alias := range hints.Aliases {
		if alias == "*" || strings.TrimSpace(alias) != alias || alias == "" {
			t.Errorf("Aliases contains an unusable entry: %q", alias)
		}
	}
}

func TestAnthropicHints_RejectedMembersGetNothing(t *testing.T) {
	cases := []struct {
		name   string
		member auth.Member
	}{
		{"disabled account", auth.Member{Key: keyDisabled, Disabled: true}},
		{"expired account", auth.Member{Key: keyExpired, Expires: "2020-01-01T00:00:00Z"}},
		{"unknown member", anthropicMember(keyNobody)},
		{"empty key", auth.Member{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hints := AnthropicHints(fixtureConfig(), tc.member, false)
			if len(hints.Profiles) != 0 || len(hints.Aliases) != 0 {
				t.Fatalf("got profiles=%v aliases=%v, want none", hints.Profiles, hints.Aliases)
			}
			if hints.BasePath != "" || hints.Note != "" {
				t.Errorf("BasePath/Note = %q/%q, want empty", hints.BasePath, hints.Note)
			}
		})
	}
	// A member whose account is disabled but whose profile still lists them is
	// still rejected: the account check dominates.
	cfg := fixtureConfig()
	cfg.Users[keyAlice].Disabled = true
	if hints := AnthropicHints(cfg, anthropicMember(keyAlice), false); len(hints.Profiles) != 0 {
		t.Errorf("disabled account still got profiles: %v", hints.Profiles)
	}
	// Super users bypass profile assignment but not a disabled account.
	cfg = fixtureConfig()
	cfg.Users[keySuper].Disabled = true
	if hints := AnthropicHints(cfg, auth.Member{Key: keySuper, Super: true, Disabled: true}, false); len(hints.Profiles) != 0 {
		t.Errorf("disabled super user still got profiles: %v", hints.Profiles)
	}
}

func TestAnthropicHints_ScheduleGroupRequiresAnthropicProtocol(t *testing.T) {
	hints := AnthropicHints(fixtureConfig(), anthropicMember(keyDave), false)
	for _, hint := range hints.Profiles {
		if hint.Name == "cc-direct" && hint.InGroup {
			t.Errorf("a responses schedule group must not make an anthropic plan in-group")
		}
	}
}

func TestAnthropicHints_NilConfig(t *testing.T) {
	hints := AnthropicHints(nil, anthropicMember(keyAlice), false)
	if hints.BasePath != "" || hints.Note != "" || len(hints.Aliases) != 0 || len(hints.Profiles) != 0 {
		t.Errorf("nil config should yield empty hints, got %+v", hints)
	}
	if hints.Aliases == nil || hints.Profiles == nil {
		t.Errorf("hints slices should be non-nil so JSON renders [] not null")
	}
}

func TestCodexHints_AliasesBecomeCatalogEntries(t *testing.T) {
	configs, note := CodexHints(fixtureConfig(), anthropicMember(keyAlice))
	if note != "" {
		t.Errorf("note = %q, want empty", note)
	}
	// rs-dup duplicates gpt-main and sorts before rs-main, so it wins the slug;
	// the dedupe keeps catalog order stable and the first definition authoritative.
	want := []CodexHint{
		{Name: "rs-dup", Suffix: "resp4", Model: "gpt-main", WireAPI: "responses"},
	}
	if !slices.Equal(configs, want) {
		t.Errorf("CodexHints = %v, want %v", configs, want)
	}
}

func TestCodexHints_FallsBackToAllowedModels(t *testing.T) {
	configs, note := CodexHints(fixtureConfig(), anthropicMember(keyCarol))
	if note != "" {
		t.Errorf("note = %q, want empty", note)
	}
	want := []CodexHint{
		{Name: "rs-fallback", Suffix: "resp2", Model: "gpt-a", WireAPI: "responses"},
		{Name: "rs-fallback", Suffix: "resp2", Model: "gpt-b", WireAPI: "responses"},
	}
	if !slices.Equal(configs, want) {
		t.Errorf("CodexHints = %v, want %v", configs, want)
	}
}

func TestCodexHints_NoteOnlyWithoutResponsesPlan(t *testing.T) {
	configs, note := CodexHints(fixtureConfig(), anthropicMember(keyNobody))
	if len(configs) != 0 || note != noResponsesProfileNote {
		t.Errorf("CodexHints = %v / %q, want no plans + 404 wording", configs, note)
	}
	// Dave has a Responses plan that simply declares no models: no catalog, but
	// also no "not assigned" note.
	configs, note = CodexHints(fixtureConfig(), anthropicMember(keyDave))
	if len(configs) != 0 || note != "" {
		t.Errorf("CodexHints = %v / %q, want empty catalog without note", configs, note)
	}
}

func TestCodexHints_SuperUserSeesEveryAlias(t *testing.T) {
	configs, _ := CodexHints(fixtureConfig(), auth.Member{Key: keySuper, Super: true})
	var models []string
	for _, hint := range configs {
		models = append(models, hint.Model)
	}
	// Profile order is by name: rs-dup, rs-fallback, rs-main, rs-nomodels.
	want := []string{"gpt-main", "gpt-a", "gpt-b"}
	if !slices.Equal(models, want) {
		t.Errorf("models = %v, want %v", models, want)
	}
}

func TestBuildCodexCatalog_JSONShape(t *testing.T) {
	catalog := BuildCodexCatalog(fixtureConfig(), anthropicMember(keyAlice))
	if catalog.DefaultModel != "gpt-main" {
		t.Errorf("DefaultModel = %q, want gpt-main", catalog.DefaultModel)
	}
	if len(catalog.Entries) != 1 {
		t.Fatalf("entries = %v", catalog.Entries)
	}
	entry := catalog.Entries[0]
	if entry.Target != "up-gpt-other" {
		t.Errorf("Target = %q, want the winning profile's upstream", entry.Target)
	}
	for _, want := range []string{
		`"slug": "gpt-main"`,
		`"description": "CC-Team alias -> up-gpt-other"`,
		`"priority": 0`,
		`"context_window": 128000`,
		`"input_modalities": ["text","image"]`,
	} {
		if !strings.Contains(catalog.JSON, want) {
			t.Errorf("catalog JSON missing %q:\n%s", want, catalog.JSON)
		}
	}
	if catalog.JSON != "{\n  \"models\": [\n"+codexCatalogEntryJSON(entry, 0)+"\n  ]\n}" {
		t.Errorf("catalog JSON framing changed:\n%s", catalog.JSON)
	}
}

func TestBuildCodexCatalog_ReasoningLevels(t *testing.T) {
	catalog := BuildCodexCatalog(fixtureConfig(), anthropicMember(keyAlice))
	var doc struct {
		Models []struct {
			Default string `json:"default_reasoning_level"`
			Levels  []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(catalog.JSON), &doc); err != nil {
		t.Fatalf("catalog JSON is not valid: %v", err)
	}
	if len(doc.Models) != 1 {
		t.Fatalf("models = %d, want 1", len(doc.Models))
	}
	if doc.Models[0].Default != "high" {
		t.Errorf("default_reasoning_level = %q, want high", doc.Models[0].Default)
	}
	got := make([]string, 0, len(doc.Models[0].Levels))
	for _, l := range doc.Models[0].Levels {
		got = append(got, l.Effort)
	}
	want := []string{"low", "medium", "high", "xhigh", "max", "ultra"}
	if !slices.Equal(got, want) {
		t.Errorf("supported_reasoning_levels = %v, want %v", got, want)
	}
}

func TestBuildCodexCatalog_ContextWindowFromProfile(t *testing.T) {
	cfg := fixtureConfig()
	member := anthropicMember(keyAlice)
	// Drop the duplicate profile so rs-main (with its 200k window) wins.
	delete(cfg.Profiles, "rs-dup")
	cfg.Profiles["rs-main"].ModelContextWindows["gpt-main"] = 200000
	catalog := BuildCodexCatalog(cfg, member)
	if len(catalog.Entries) != 1 {
		t.Fatalf("entries = %v", catalog.Entries)
	}
	if catalog.Entries[0].ContextWindow != 200000 {
		t.Errorf("ContextWindow = %d, want 200000", catalog.Entries[0].ContextWindow)
	}
	for _, want := range []string{`"context_window": 200000`, `"max_context_window": 200000`} {
		if !strings.Contains(catalog.JSON, want) {
			t.Errorf("catalog JSON missing %q", want)
		}
	}
	// Every Codex alias always accepts images, whatever modelMultimodal says.
	if !catalog.Entries[0].Multimodal {
		t.Errorf("Codex entries must be multimodal")
	}
}

func TestBuildCodexCatalog_EmptyForUnknownMember(t *testing.T) {
	catalog := BuildCodexCatalog(fixtureConfig(), anthropicMember(keyNobody))
	if len(catalog.Entries) != 0 || catalog.DefaultModel != "" {
		t.Errorf("catalog = %+v, want empty", catalog)
	}
	if catalog.JSON != EmptyCodexCatalogJSON {
		t.Errorf("JSON = %q, want the empty catalog", catalog.JSON)
	}
}

func profileNames(hints []ProfileHint) []string {
	names := make([]string, 0, len(hints))
	for _, hint := range hints {
		names = append(names, hint.Name)
	}
	return names
}

func TestAnthropicHints_PointsMemberFlagDoesNotOverrideGroupEntry(t *testing.T) {
	cfg := fixtureConfig()
	cfg.Profiles["cc-group"].AllowDirectConnect = true

	// Bob is covered by the group entry; allowDirectConnect must not switch the
	// recommendation away from the suffix-less entry.
	hints := AnthropicHints(cfg, anthropicMember(keyBob), true)
	if hints.BasePath != "" || hints.Note != "" {
		t.Fatalf("BasePath/Note = %q/%q, want the plain group entry", hints.BasePath, hints.Note)
	}
	found := false
	for _, ph := range hints.Profiles {
		if ph.Name == "cc-group" {
			found = true
			if !ph.AllowDirectConnect {
				t.Fatalf("cc-group hint AllowDirectConnect = false, want true")
			}
			if !ph.InGroup {
				t.Fatalf("cc-group hint InGroup = false, want true")
			}
		}
	}
	if !found {
		t.Fatal("cc-group hint missing")
	}
}

func TestAnthropicHints_PointsMemberDirectSuffixStillWins(t *testing.T) {
	cfg := fixtureConfig()
	cfg.Profiles["cc-group"].AllowDirectConnect = true
	// Dave can reach cc-direct (not in any group) and nothing group-covered,
	// so the non-group suffix entry stays the recommendation.
	hints := AnthropicHints(cfg, anthropicMember(keyDave), true)
	if hints.BasePath != "/d1" {
		t.Fatalf("BasePath = %q, want /d1", hints.BasePath)
	}
}
