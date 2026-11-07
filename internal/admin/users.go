package admin

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// handleGlobalUserSave serves POST /api/global-user/save. It replaces the
// global user directory and/or the member list of one profile.
func (s *Server) handleGlobalUserSave(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, &body, 512<<10) {
		return
	}
	usersRaw, hasUsers := body["users"]
	profileUsersRaw, hasProfileUsers := body["profileUsers"]
	if inner, ok := body["profileUsers"].(map[string]any); ok {
		_ = inner
	}
	profileSuffix := strings.TrimSpace(stringParam(body, "profileSuffix", "profile", "suffix"))
	if !hasUsers && !hasProfileUsers {
		writeError(w, http.StatusBadRequest, "invalid_request", "users or profileUsers is required")
		return
	}

	var (
		userCount int
		assigned  int
	)
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		if hasUsers {
			entries, ok := usersRaw.(map[string]any)
			if !ok {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "users must be an object keyed by user key")
			}
			parsed, err := parseGlobalUsers(entries)
			if err != nil {
				return err
			}
			next.Users = parsed
		}
		if hasProfileUsers {
			profileName := resolveProfileName(next, profileSuffix)
			if profileName == "" {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "profileSuffix %q does not match a profile", profileSuffix)
			}
			entries, ok := profileUsersRaw.(map[string]any)
			if !ok {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "profileUsers must be an object keyed by user key")
			}
			profile := next.Profiles[profileName]
			members := make(map[string]*config.ProfileUser, len(entries))
			for rawKey, rawValue := range entries {
				key := strings.TrimSpace(rawKey)
				if key == "" || len(key) > 128 {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "invalid member key %q", rawKey)
				}
				if next.Users[key] == nil {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "member %q is not a global user", key)
				}
				member := &config.ProfileUser{Key: key}
				switch value := rawValue.(type) {
				case string:
					if strings.TrimSpace(value) != "" {
						member.Key = strings.TrimSpace(value)
					}
				case map[string]any:
					if err := unmarshalInto(value, member); err != nil {
						return apiErrorf(http.StatusBadRequest, "invalid_request", "invalid member entry %q: %v", key, err)
					}
					if strings.TrimSpace(member.Key) == "" {
						member.Key = key
					}
				default:
					return apiErrorf(http.StatusBadRequest, "invalid_request", "invalid member entry %q", key)
				}
				members[key] = member
			}
			profile.Users = members
			assigned = len(members)
		}
		userCount = len(next.Users)
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "user.save", "config.users",
		fmt.Sprintf("users=%d members=%d suffix=%s", userCount, assigned, profileSuffix))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"userCount":     userCount,
		"assigned":      assigned,
		"profileSuffix": profileSuffix,
	})
}

// handleGlobalUserDelete serves POST /api/global-user/delete.
func (s *Server) handleGlobalUserDelete(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, &body, 64<<10) {
		return
	}
	key := strings.TrimSpace(stringParam(body, "key", "username", "userKey"))
	if key == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "key is required")
		return
	}
	var detached int
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		if next.Users[key] == nil {
			return apiErrorf(http.StatusNotFound, "user_not_found", "user %q does not exist", key)
		}
		delete(next.Users, key)
		for _, profile := range next.Profiles {
			if profile == nil || profile.Users == nil {
				continue
			}
			if _, exists := profile.Users[key]; exists {
				delete(profile.Users, key)
				detached++
			}
		}
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "user.delete", key, fmt.Sprintf("detachedProfiles=%d", detached))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": key, "detachedProfiles": detached})
}

// parseGlobalUsers normalizes the users object into typed config users.
func parseGlobalUsers(entries map[string]any) (map[string]*config.User, error) {
	if len(entries) == 0 {
		return map[string]*config.User{}, nil
	}
	out := make(map[string]*config.User, len(entries))
	for rawKey, rawValue := range entries {
		key := strings.TrimSpace(rawKey)
		if key == "" || len(key) > 128 || strings.ContainsAny(key, " \t\r\n") {
			return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "invalid user key %q", rawKey)
		}
		user := &config.User{Username: key}
		switch value := rawValue.(type) {
		case string:
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				user.Username = trimmed
			}
		case map[string]any:
			var parsed struct {
				Username  string `json:"username"`
				ExpiresAt any    `json:"expiresAt"`
				Disabled  bool   `json:"disabled"`
				SuperUser bool   `json:"superUser"`
			}
			if err := unmarshalInto(value, &parsed); err != nil {
				return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "invalid user entry %q: %v", key, err)
			}
			if username := strings.TrimSpace(parsed.Username); username != "" {
				user.Username = username
			}
			expires, err := parseExpiresAt(parsed.ExpiresAt)
			if err != nil {
				return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "user %q: %v", key, err)
			}
			user.ExpiresAt = expires
			user.Disabled = parsed.Disabled
			user.SuperUser = parsed.SuperUser
		case nil:
			// keep defaults
		default:
			return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "invalid user entry %q", key)
		}
		out[key] = user
	}
	return out, nil
}

// parseExpiresAt accepts an empty value, YYYY-MM-DD or an RFC3339 timestamp.
func parseExpiresAt(raw any) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	value, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("expiresAt must be a date string")
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	for _, layout := range []string{"2006-01-02", time.RFC3339, "2006-01-02T15:04:05"} {
		if _, err := time.Parse(layout, value); err == nil {
			return &value, nil
		}
	}
	if _, err := time.Parse("2006-01-02", value[:min(len(value), 10)]); err == nil && len(value) <= 10 {
		return &value, nil
	}
	return nil, fmt.Errorf("expiresAt must be YYYY-MM-DD or RFC3339")
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
