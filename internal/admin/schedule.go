package admin

import (
	"fmt"
	"net/http"
	"strings"

	"cc-team-go/internal/config"
	"cc-team-go/internal/schedule"
)

// scheduleProtocols are the protocols with schedule state.
var scheduleProtocols = []config.Protocol{config.ProtocolAnthropic, config.ProtocolResponses}

// scheduleView renders the full scheduling state plus the currently effective
// group for every protocol.
func (s *Server) scheduleView(cfg *config.Config) map[string]any {
	effective := make(map[string]any, len(scheduleProtocols))
	at := s.now()
	for _, protocol := range scheduleProtocols {
		group, source := schedule.Resolve(cfg, protocol, at)
		members := schedule.GroupMembers(cfg, protocol, group)
		effective[string(protocol)] = map[string]any{
			"group":   group,
			"source":  source,
			"members": members,
		}
	}
	return map[string]any{
		"ok":        true,
		"groups":    toAny(cfg.ScheduleGroups),
		"rules":     toAny(cfg.ScheduleRules),
		"override":  toAny(cfg.ScheduleOverride),
		"effective": effective,
		"baseGroup": schedule.BaseGroupName,
		"now":       at.UTC().Format("2006-01-02T15:04:05Z07:00"),
	}
}

// handleScheduleGet serves GET /api/schedule.
func (s *Server) handleScheduleGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.scheduleView(s.cfg.Current()))
}

// validScheduleGroupName applies the shared group name rules.
func validScheduleGroupName(name string) bool {
	return name != "" && len(name) <= 24 && !strings.HasPrefix(name, "@")
}

// scheduleProtocol parses and validates a protocol body/query value.
func scheduleProtocol(value string) (config.Protocol, bool) {
	switch config.Protocol(strings.ToLower(strings.TrimSpace(value))) {
	case config.ProtocolAnthropic:
		return config.ProtocolAnthropic, true
	case config.ProtocolResponses:
		return config.ProtocolResponses, true
	default:
		return "", false
	}
}

// handleScheduleGroupsSet serves POST /api/schedule/groups (replace one
// protocol's group table).
func (s *Server) handleScheduleGroupsSet(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	protocol, valid := scheduleProtocol(stringField(body, "protocol"))
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid_request", "protocol must be anthropic or responses")
		return
	}
	raw, present := body["groups"]
	if !present || raw == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "groups is required")
		return
	}
	if _, ok := raw.(map[string]any); !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "groups must be an object keyed by group name")
		return
	}
	protoName := string(protocol)
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		if next.ScheduleGroups == nil {
			next.ScheduleGroups = map[string]map[string]*config.ScheduleGroup{}
		}
		// Replace, not merge: start from an empty table for this protocol.
		next.ScheduleGroups[protoName] = map[string]*config.ScheduleGroup{}
		return applyScheduleGroups(next, map[string]any{protoName: raw})
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	cfg := s.cfg.Current()
	s.auditCategory(r, "admin", "schedule.groups", protoName, fmt.Sprintf("groups=%d", len(cfg.ScheduleGroups[protoName])))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "protocol": protoName, "groups": toAny(cfg.ScheduleGroups[protoName]), "schedule": s.scheduleView(cfg), "configVersion": s.cfg.Version()})
}

// handleScheduleGroupDelete serves POST /api/schedule/groups-delete.
func (s *Server) handleScheduleGroupDelete(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	protocol, valid := scheduleProtocol(stringField(body, "protocol"))
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid_request", "protocol must be anthropic or responses")
		return
	}
	name := stringField(body, "group", "name")
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "group is required")
		return
	}
	protoName := string(protocol)
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		if next.ScheduleGroups[protoName][name] == nil {
			return apiErrorf(http.StatusNotFound, "not_found", "schedule group %q does not exist", name)
		}
		for i, rule := range next.ScheduleRules[protoName] {
			if rule.Group == name {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule group %q is referenced by rule %d", name, i+1)
			}
		}
		if override := next.ScheduleOverride[protoName]; override != nil && override.Group == name {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule group %q is referenced by the active override", name)
		}
		delete(next.ScheduleGroups[protoName], name)
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "schedule.group_delete", protoName, "group="+name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": name, "schedule": s.scheduleView(s.cfg.Current())})
}

// handleScheduleGroupRename serves POST /api/schedule/groups-rename.
func (s *Server) handleScheduleGroupRename(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	protocol, valid := scheduleProtocol(stringField(body, "protocol"))
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid_request", "protocol must be anthropic or responses")
		return
	}
	from := stringField(body, "from", "group", "name")
	to := stringField(body, "to", "newName", "new_name")
	if from == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "group is required")
		return
	}
	if !validScheduleGroupName(to) {
		writeError(w, http.StatusBadRequest, "invalid_request", "new group name must be 1..24 characters and not start with @")
		return
	}
	protoName := string(protocol)
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		groups := next.ScheduleGroups[protoName]
		group := groups[from]
		if group == nil {
			return apiErrorf(http.StatusNotFound, "not_found", "schedule group %q does not exist", from)
		}
		if groups[to] != nil {
			return apiErrorf(http.StatusConflict, "conflict", "schedule group %q already exists", to)
		}
		delete(groups, from)
		group.Protocol = protocol
		groups[to] = group
		for i := range next.ScheduleRules[protoName] {
			if next.ScheduleRules[protoName][i].Group == from {
				next.ScheduleRules[protoName][i].Group = to
			}
		}
		if override := next.ScheduleOverride[protoName]; override != nil && override.Group == from {
			override.Group = to
		}
		return ensureScheduleReferences(next)
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "schedule.group_rename", protoName, fmt.Sprintf("%s -> %s", from, to))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "from": from, "to": to, "schedule": s.scheduleView(s.cfg.Current())})
}

// handleScheduleRulesSet serves POST /api/schedule/rules (replace one
// protocol's rule list).
func (s *Server) handleScheduleRulesSet(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	protocol, valid := scheduleProtocol(stringField(body, "protocol"))
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid_request", "protocol must be anthropic or responses")
		return
	}
	raw, present := body["rules"]
	if !present {
		raw = []any{}
	}
	if raw != nil {
		if _, ok := raw.([]any); !ok {
			writeError(w, http.StatusBadRequest, "invalid_request", "rules must be a list")
			return
		}
	}
	protoName := string(protocol)
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		if next.ScheduleRules == nil {
			next.ScheduleRules = map[string][]config.ScheduleRule{}
		}
		delete(next.ScheduleRules, protoName)
		return applyScheduleRules(next, map[string]any{protoName: raw})
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "schedule.rules", protoName, fmt.Sprintf("rules=%d", len(s.cfg.Current().ScheduleRules[protoName])))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "protocol": protoName, "rules": toAny(s.cfg.Current().ScheduleRules[protoName]), "schedule": s.scheduleView(s.cfg.Current())})
}

// handleScheduleOverrideSet serves POST /api/schedule/override.
func (s *Server) handleScheduleOverrideSet(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	protocol, valid := scheduleProtocol(stringField(body, "protocol"))
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid_request", "protocol must be anthropic or responses")
		return
	}
	protoName := string(protocol)
	action := strings.ToLower(stringField(body, "action"))
	if action != "" && action != "clear" && action != "set" {
		writeError(w, http.StatusBadRequest, "invalid_request", "action must be set or clear")
		return
	}
	group := stringField(body, "group")
	var patch map[string]any
	if action == "clear" || (action == "" && group == "") {
		patch = map[string]any{protoName: nil}
	} else {
		if group == "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "group is required")
			return
		}
		until := stringField(body, "until")
		patch = map[string]any{protoName: map[string]any{
			"protocol": protoName,
			"group":    group,
			"until":    until,
		}}
	}
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		if err := applyScheduleOverride(next, patch); err != nil {
			return err
		}
		if action != "clear" && group != "" {
			// A set override must name an existing, non-empty group.
			if next.ScheduleGroups[protoName][group] == nil {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule group %q does not exist", group)
			}
		}
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	detail := "cleared"
	if action != "clear" && group != "" {
		detail = "group=" + group
	}
	s.auditCategory(r, "admin", "schedule.override", protoName, detail)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "protocol": protoName, "schedule": s.scheduleView(s.cfg.Current())})
}
