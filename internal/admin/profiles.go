package admin

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"cc-team-go/internal/config"
)

// handleProfileSave serves POST /api/profile/save. It creates or updates one
// profile from a partial JSON payload (23 config fields supported).
func (s *Server) handleProfileSave(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, &body, 256<<10) {
		return
	}
	patch := map[string]any{}
	if nested, ok := body["profile"].(map[string]any); ok {
		patch = nested
	} else {
		for key, value := range body {
			if key == "name" || key == "profile" {
				if _, isString := value.(string); isString {
					continue
				}
			}
			patch[key] = value
		}
	}
	name := strings.TrimSpace(stringParam(body, "name", "profile"))

	var (
		created bool
		view    map[string]any
	)
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		if name == "" {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile name is required")
		}
		if len(name) > 40 || strings.ContainsAny(name, "/\\") {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile name must be 1..40 characters without slashes")
		}
		existing := next.Profiles[name]
		base := map[string]any{}
		if existing != nil {
			base = toMap(existing)
			if upstream, ok := patch["upstream"].(string); ok && isMasked(upstream) {
				patch["upstream"] = existing.Upstream
			}
		}
		merged := mergeMaps(base, patch)
		var p config.Profile
		if err := unmarshalInto(merged, &p); err != nil {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "invalid profile payload: %v", err)
		}
		p.Name = name
		if p.Protocol == "" {
			p.Protocol = config.ProtocolAnthropic
		}
		if p.Protocol != config.ProtocolAnthropic && p.Protocol != config.ProtocolResponses {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile protocol must be anthropic or responses")
		}
		p.Suffix = normalizeSuffix(p.Suffix)
		if p.Suffix == "" {
			p.Suffix = deriveSuffix(name)
		}
		if err := ensureUniqueSuffix(next, name, p.Suffix); err != nil {
			return err
		}
		p.Upstream = strings.TrimSpace(p.Upstream)
		if p.Upstream == "" {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile upstream is required")
		}
		if !isHTTPURL(p.Upstream) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile upstream must be an http(s) URL")
		}
		for key := range p.Users {
			if next.Users[key] == nil {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "profile member %q is not a global user", key)
			}
		}
		if p.Users == nil && existing != nil {
			p.Users = existing.Users
		}
		pool := strings.TrimSpace(p.QuotaPool)
		if pool == "" && existing != nil {
			pool = existing.QuotaPool
		}
		if pool != "" {
			if next.QuotaPools == nil {
				next.QuotaPools = map[string]*config.QuotaPool{}
			}
			if next.QuotaPools[pool] == nil {
				next.QuotaPools[pool] = &config.QuotaPool{Label: name, Users: map[string]*config.QuotaPoolUser{}}
			}
			p.QuotaPool = pool
		}
		if p.Protocol == config.ProtocolAnthropic {
			p.ResponsesPath = ""
		} else if strings.TrimSpace(p.ResponsesPath) == "" {
			p.ResponsesPath = "/v1/responses"
		}
		if p.AllowedModels == nil {
			p.AllowedModels = []string{}
		}
		next.Profiles[name] = &p
		if existing == nil {
			created = true
			switch p.Protocol {
			case config.ProtocolAnthropic:
				next.DefaultProfileGroup = appendUnique(next.DefaultProfileGroup, name)
			case config.ProtocolResponses:
				next.ResponsesProfileGroup = appendUnique(next.ResponsesProfileGroup, name)
			}
		}
		view = profileView(name, &p)
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	action := "profile.save"
	if created {
		action = "profile.create"
	}
	s.auditEvent(r, action, name, fmt.Sprintf("created=%t", created))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "created": created, "profile": view})
}

// handleProfileDelete serves POST /api/profile/delete.
func (s *Server) handleProfileDelete(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, &body, 64<<10) {
		return
	}
	name := strings.TrimSpace(stringParam(body, "name", "profile", "suffix"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "profile name is required")
		return
	}
	var deleted string
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		resolved := resolveProfileName(next, name)
		if resolved == "" {
			return apiErrorf(http.StatusNotFound, "profile_not_found", "profile %q does not exist", name)
		}
		deleted = resolved
		delete(next.Profiles, resolved)
		next.DefaultProfileGroup = removeString(next.DefaultProfileGroup, resolved)
		next.ResponsesProfileGroup = removeString(next.ResponsesProfileGroup, resolved)
		pruneScheduleForProfile(next, resolved)
		markGroupDefaults(next)
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "profile.delete", deleted, "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted})
}

// handleProfileRename serves POST /api/profile/rename.
func (s *Server) handleProfileRename(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, &body, 64<<10) {
		return
	}
	name := strings.TrimSpace(stringParam(body, "name", "profile", "suffix"))
	newName := strings.TrimSpace(stringParam(body, "newName", "to", "rename"))
	if name == "" || newName == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "name and newName are required")
		return
	}
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		oldName := resolveProfileName(next, name)
		if oldName == "" {
			return apiErrorf(http.StatusNotFound, "profile_not_found", "profile %q does not exist", name)
		}
		if len(newName) > 40 || strings.ContainsAny(newName, "/\\") {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "new profile name must be 1..40 characters without slashes")
		}
		if next.Profiles[newName] != nil && newName != oldName {
			return apiErrorf(http.StatusConflict, "profile_exists", "profile %q already exists", newName)
		}
		profile := next.Profiles[oldName]
		if newName != oldName {
			delete(next.Profiles, oldName)
			profile.Name = newName
			next.Profiles[newName] = profile
		}
		next.DefaultProfileGroup = renameString(next.DefaultProfileGroup, oldName, newName)
		next.ResponsesProfileGroup = renameString(next.ResponsesProfileGroup, oldName, newName)
		for _, groups := range next.ScheduleGroups {
			for _, group := range groups {
				if group == nil {
					continue
				}
				for i, member := range group.Members {
					if member == oldName {
						group.Members[i] = newName
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "profile.rename", name, "to="+newName)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": newName})
}

// handleProfileClone serves POST /api/profile/clone.
func (s *Server) handleProfileClone(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, &body, 64<<10) {
		return
	}
	name := strings.TrimSpace(stringParam(body, "name", "profile", "suffix"))
	requested := strings.TrimSpace(stringParam(body, "newName", "to"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "profile name is required")
		return
	}
	var view map[string]any
	var cloneName string
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		source := resolveProfileName(next, name)
		if source == "" {
			return apiErrorf(http.StatusNotFound, "profile_not_found", "profile %q does not exist", name)
		}
		base := requested
		if base == "" {
			base = source + "-copy"
		}
		cloneName = uniqueProfileName(next, base)
		var clone config.Profile
		if err := unmarshalInto(toMap(next.Profiles[source]), &clone); err != nil {
			return apiErrorf(http.StatusInternalServerError, "internal_error", "failed to clone profile")
		}
		clone.Name = cloneName
		clone.Users = nil
		clone.IsDefault = false
		clone.Suffix = uniqueSuffix(next, cloneName, next.Profiles[source].Suffix+"-copy")
		next.Profiles[cloneName] = &clone
		view = profileView(cloneName, &clone)
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "profile.clone", cloneName, "source="+name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": view})
}

// handleProfileDefault serves POST /api/profile/default.
func (s *Server) handleProfileDefault(w http.ResponseWriter, r *http.Request) {
	s.setDefaultProfile(w, r, "profile.default")
}

// handleProfileSwitch serves POST /api/profile/switch.
func (s *Server) handleProfileSwitch(w http.ResponseWriter, r *http.Request) {
	s.setDefaultProfile(w, r, "profile.switch")
}

func (s *Server) setDefaultProfile(w http.ResponseWriter, r *http.Request, action string) {
	var body map[string]any
	if !readJSON(w, r, &body, 64<<10) {
		return
	}
	name := strings.TrimSpace(stringParam(body, "name", "profile", "suffix"))
	protocol := config.Protocol(strings.TrimSpace(stringParam(body, "protocol")))
	var (
		picked      string
		pickedProto config.Protocol
	)
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		if protocol != "" && protocol != config.ProtocolAnthropic && protocol != config.ProtocolResponses {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "protocol must be anthropic or responses")
		}
		resolved := ""
		if name != "" {
			resolved = resolveProfileName(next, name)
		} else {
			proto := protocol
			if proto == "" {
				proto = config.ProtocolAnthropic
			}
			if profile := defaultProfileFor(next, proto); profile != nil {
				resolved = profile.Name
			}
		}
		if resolved == "" {
			return apiErrorf(http.StatusNotFound, "profile_not_found", "no matching profile")
		}
		profile := next.Profiles[resolved]
		if profile == nil {
			return apiErrorf(http.StatusNotFound, "profile_not_found", "profile %q does not exist", name)
		}
		if protocol != "" && profile.Protocol != protocol {
			return apiErrorf(http.StatusBadRequest, "protocol_mismatch", "profile %q belongs to protocol %s", resolved, profile.Protocol)
		}
		picked, pickedProto = resolved, profile.Protocol
		for otherName, other := range next.Profiles {
			if other.Protocol == profile.Protocol {
				other.IsDefault = otherName == resolved
			}
		}
		switch profile.Protocol {
		case config.ProtocolAnthropic:
			next.DefaultProfileGroup = moveToFront(next.DefaultProfileGroup, resolved)
		case config.ProtocolResponses:
			next.ResponsesProfileGroup = moveToFront(next.ResponsesProfileGroup, resolved)
		}
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, action, picked, "protocol="+string(pickedProto))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": picked, "protocol": string(pickedProto)})
}

// handleProfileDefaultGroup serves POST /api/profile/default-group.
func (s *Server) handleProfileDefaultGroup(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, &body, 128<<10) {
		return
	}
	protocol := config.Protocol(strings.TrimSpace(stringParam(body, "protocol")))
	if protocol == "" {
		protocol = config.ProtocolAnthropic
	}
	raw := body["group"]
	if raw == nil {
		raw = body["profiles"]
	}
	names, err := stringList(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "group must be a list of profile names")
		return
	}
	err = s.cfg.Update(r.Context(), func(next *config.Config) error {
		switch protocol {
		case config.ProtocolAnthropic:
			return applyAnthropicGroup(next, names)
		case config.ProtocolResponses:
			return applyResponsesGroup(next, names)
		default:
			return apiErrorf(http.StatusBadRequest, "invalid_request", "protocol must be anthropic or responses")
		}
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "profile.group_set", string(protocol), strings.Join(names, ","))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "protocol": string(protocol), "group": names})
}

// handleProfileExport serves GET/POST /api/profile/export with a share code.
func (s *Server) handleProfileExport(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("profile"))
	if name == "" {
		name = strings.TrimSpace(r.URL.Query().Get("name"))
	}
	if name == "" {
		name = strings.TrimSpace(r.URL.Query().Get("suffix"))
	}
	if r.Method == http.MethodPost {
		var body map[string]any
		if !readJSON(w, r, &body, 64<<10) {
			return
		}
		name = strings.TrimSpace(stringParam(body, "profile", "name", "suffix"))
	}
	cfg := s.cfg.Current()
	resolved := resolveProfileName(cfg, name)
	if resolved == "" {
		writeError(w, http.StatusNotFound, "profile_not_found", "profile not found")
		return
	}
	profile := cfg.Profiles[resolved]
	exported := toMap(profile)
	exported["name"] = ""
	exported["users"] = nil
	exported["isDefault"] = false
	exported["quotaPool"] = ""
	envelope := map[string]any{
		"codeFormat":  "cc-team-profile",
		"codeVersion": 1,
		"name":        resolved,
		"suffix":      profile.Suffix,
		"protocol":    string(profile.Protocol),
		"profile":     exported,
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to encode profile")
		return
	}
	code := base64.RawURLEncoding.EncodeToString(raw)
	s.auditEvent(r, "profile.export", resolved, "")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"code":     code,
		"name":     resolved,
		"suffix":   profile.Suffix,
		"protocol": string(profile.Protocol),
	})
}

// handleProfileImport serves POST /api/profile/import with a share code.
func (s *Server) handleProfileImport(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, &body, 512<<10) {
		return
	}
	code := strings.TrimSpace(stringParam(body, "code"))
	if code == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "code is required")
		return
	}
	envelope, err := decodeProfileCode(code)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_code", err.Error())
		return
	}
	profileMap, ok := envelope["profile"].(map[string]any)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_code", "share code does not contain a profile")
		return
	}
	var p config.Profile
	if err := unmarshalInto(profileMap, &p); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_code", "share code profile is invalid")
		return
	}
	name := strings.TrimSpace(stringParam(body, "name"))
	if name == "" {
		name = strings.TrimSpace(fmt.Sprint(envelope["name"]))
	}
	suffix := strings.TrimSpace(stringParam(body, "suffix"))
	if suffix == "" {
		suffix = strings.TrimSpace(fmt.Sprint(envelope["suffix"]))
	}
	if protocol := strings.TrimSpace(stringParam(body, "protocol")); protocol != "" {
		p.Protocol = config.Protocol(protocol)
	} else if value, exists := envelope["protocol"].(string); exists && p.Protocol == "" {
		p.Protocol = config.Protocol(value)
	}
	if upstream := strings.TrimSpace(stringParam(body, "upstream")); upstream != "" {
		p.Upstream = upstream
	}
	if pool := strings.TrimSpace(stringParam(body, "quotaPool")); pool != "" {
		p.QuotaPool = pool
	}
	if path := strings.TrimSpace(stringParam(body, "responsesPath")); path != "" {
		p.ResponsesPath = path
	}
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "name is required")
		return
	}
	var importedSuffix string
	err = s.cfg.Update(r.Context(), func(next *config.Config) error {
		if next.Profiles[name] != nil {
			return apiErrorf(http.StatusConflict, "profile_exists", "profile %q already exists", name)
		}
		if len(name) > 40 || strings.ContainsAny(name, "/\\") {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile name must be 1..40 characters without slashes")
		}
		p.Name = name
		p.IsDefault = false
		p.Users = nil
		if p.Protocol == "" {
			p.Protocol = config.ProtocolAnthropic
		}
		if p.Protocol != config.ProtocolAnthropic && p.Protocol != config.ProtocolResponses {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile protocol must be anthropic or responses")
		}
		p.Suffix = normalizeSuffix(suffix)
		if p.Suffix == "" {
			p.Suffix = deriveSuffix(name)
		}
		if err := ensureUniqueSuffix(next, name, p.Suffix); err != nil {
			return err
		}
		p.Upstream = strings.TrimSpace(p.Upstream)
		if p.Upstream == "" || !isHTTPURL(p.Upstream) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile upstream must be an http(s) URL")
		}
		if pool := strings.TrimSpace(p.QuotaPool); pool != "" {
			if next.QuotaPools == nil {
				next.QuotaPools = map[string]*config.QuotaPool{}
			}
			if next.QuotaPools[pool] == nil {
				next.QuotaPools[pool] = &config.QuotaPool{Label: pool, Users: map[string]*config.QuotaPoolUser{}}
			}
		}
		if p.Protocol == config.ProtocolAnthropic {
			p.ResponsesPath = ""
		}
		next.Profiles[name] = &p
		switch p.Protocol {
		case config.ProtocolAnthropic:
			next.DefaultProfileGroup = appendUnique(next.DefaultProfileGroup, name)
		case config.ProtocolResponses:
			next.ResponsesProfileGroup = appendUnique(next.ResponsesProfileGroup, name)
		}
		importedSuffix = p.Suffix
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "profile.import", name, "suffix="+importedSuffix)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name, "suffix": importedSuffix})
}

// decodeProfileCode accepts a base64 share code or its raw JSON form.
func decodeProfileCode(code string) (map[string]any, error) {
	raw := []byte(strings.TrimSpace(code))
	if decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(code)); err == nil {
		raw = decoded
	} else if decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(code)); err == nil {
		raw = decoded
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("invalid share code")
	}
	format := strings.TrimSpace(fmt.Sprint(envelope["codeFormat"]))
	switch format {
	case "cc-team-profile", "token-monitor-profile":
	case "":
		return nil, fmt.Errorf("invalid share code format")
	default:
		return nil, fmt.Errorf("unsupported share code format %q", format)
	}
	version, _ := envelope["codeVersion"].(float64)
	if int(version) < 1 {
		return nil, fmt.Errorf("unsupported share code version")
	}
	return envelope, nil
}

// ---- profile helpers ----

func stringParam(body map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := body[key].(string); ok {
			return value
		}
	}
	return ""
}

// resolveProfileName maps a profile name or suffix to the profile map key.
func resolveProfileName(cfg *config.Config, nameOrSuffix string) string {
	nameOrSuffix = strings.TrimSpace(nameOrSuffix)
	if nameOrSuffix == "" {
		return ""
	}
	if cfg.Profiles[nameOrSuffix] != nil {
		return nameOrSuffix
	}
	for name, profile := range cfg.Profiles {
		if profile == nil {
			continue
		}
		if strings.EqualFold(profile.Suffix, nameOrSuffix) {
			return name
		}
	}
	return ""
}

func defaultProfileFor(cfg *config.Config, protocol config.Protocol) *config.Profile {
	var group []string
	switch protocol {
	case config.ProtocolAnthropic:
		group = cfg.DefaultProfileGroup
	case config.ProtocolResponses:
		group = cfg.ResponsesProfileGroup
	}
	for _, name := range group {
		if profile := cfg.Profiles[name]; profile != nil && profile.Protocol == protocol {
			return profile
		}
	}
	for _, profile := range cfg.Profiles {
		if profile != nil && profile.Protocol == protocol && profile.IsDefault {
			return profile
		}
	}
	return nil
}

func normalizeSuffix(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	value = strings.Trim(value, "-._")
	if len(value) > 40 {
		value = strings.Trim(value[:40], "-._")
	}
	return value
}

// deriveSuffix builds a URL-safe suffix from a profile name.
func deriveSuffix(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	var builder strings.Builder
	for _, r := range lower {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			builder.WriteRune(r)
		default:
			builder.WriteRune('-')
		}
	}
	return normalizeSuffix(builder.String())
}

func ensureUniqueSuffix(cfg *config.Config, name, suffix string) error {
	if suffix == "" {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "profile suffix is required")
	}
	for other, profile := range cfg.Profiles {
		if other == name || profile == nil {
			continue
		}
		if strings.EqualFold(profile.Suffix, suffix) {
			return apiErrorf(http.StatusConflict, "duplicate_suffix", "suffix %q is already used by profile %q", suffix, other)
		}
	}
	return nil
}

func uniqueProfileName(cfg *config.Config, base string) string {
	name := base
	for i := 2; cfg.Profiles[name] != nil; i++ {
		name = fmt.Sprintf("%s%d", base, i)
	}
	return name
}

func uniqueSuffix(cfg *config.Config, name, base string) string {
	suffix := normalizeSuffix(base)
	if suffix == "" {
		suffix = deriveSuffix(name)
	}
	for i := 2; ; i++ {
		conflict := false
		for other, profile := range cfg.Profiles {
			if other == name || profile == nil {
				continue
			}
			if strings.EqualFold(profile.Suffix, suffix) {
				conflict = true
				break
			}
		}
		if !conflict {
			return suffix
		}
		suffix = normalizeSuffix(fmt.Sprintf("%s%d", base, i))
	}
}

func appendUnique(list []string, value string) []string {
	for _, item := range list {
		if item == value {
			return list
		}
	}
	return append(list, value)
}

func removeString(list []string, value string) []string {
	out := list[:0]
	for _, item := range list {
		if item != value {
			out = append(out, item)
		}
	}
	return out
}

func renameString(list []string, from, to string) []string {
	for i, item := range list {
		if item == from {
			list[i] = to
		}
	}
	// drop duplicates while preserving order
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}

func moveToFront(list []string, value string) []string {
	out := []string{value}
	for _, item := range list {
		if item != value {
			out = append(out, item)
		}
	}
	return out
}

// markGroupDefaults re-marks each protocol group head as the default profile.
func markGroupDefaults(cfg *config.Config) {
	for _, p := range cfg.Profiles {
		if p != nil {
			p.IsDefault = false
		}
	}
	for _, group := range [][]string{cfg.DefaultProfileGroup, cfg.ResponsesProfileGroup} {
		if len(group) == 0 {
			continue
		}
		if profile := cfg.Profiles[group[0]]; profile != nil {
			profile.IsDefault = true
		}
	}
}

// pruneScheduleForProfile removes a profile from schedule groups and drops
// groups, rules and overrides left empty by the removal.
func pruneScheduleForProfile(cfg *config.Config, profile string) {
	for protocol, groups := range cfg.ScheduleGroups {
		for name, group := range groups {
			if group == nil {
				continue
			}
			group.Members = removeString(group.Members, profile)
			if len(group.Members) == 0 {
				delete(groups, name)
			}
		}
		rules := cfg.ScheduleRules[protocol]
		kept := rules[:0]
		for _, rule := range rules {
			if groups[rule.Group] != nil {
				kept = append(kept, rule)
			}
		}
		cfg.ScheduleRules[protocol] = kept
	}
	for protocol, item := range cfg.ScheduleOverride {
		if item == nil || item.Group == "" {
			continue
		}
		if cfg.ScheduleGroups[protocol] == nil || cfg.ScheduleGroups[protocol][item.Group] == nil {
			delete(cfg.ScheduleOverride, protocol)
		}
	}
}
