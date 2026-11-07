package production

import (
	"context"
	"encoding/json"
	"strings"
)

// maxObservationCursors bounds the in-memory session cursor map; when it grows
// past the cap the map is reset (a fresh cursor can only re-ingest events with
// the same tool_id, which Ingest deduplicates).
const maxObservationCursors = 4096

// Enabled reports whether production tracking is currently switched on.
func (s *Service) Enabled(ctx context.Context) bool {
	settings, err := s.Settings(ctx)
	if err != nil {
		return false
	}
	return settings.Enabled
}

// ObserveBody parses one raw request body and ingests newly observed tool
// events. It is the gateway-facing entry: parsing only happens while tracking
// is enabled, and events are deduplicated on tool_id by Ingest.
func (s *Service) ObserveBody(ctx context.Context, meta IngestMeta, protocol string, body []byte) (int, error) {
	if !s.Enabled(ctx) || len(body) == 0 {
		return 0, nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return 0, nil
	}
	return s.ObserveParsed(ctx, meta, protocol, parsed)
}

// ObserveParsed extracts events from an already-parsed request body.
func (s *Service) ObserveParsed(ctx context.Context, meta IngestMeta, protocol string, parsed map[string]any) (int, error) {
	settings, err := s.Settings(ctx)
	if err != nil || !settings.Enabled || len(parsed) == 0 {
		return 0, err
	}
	opts := ExtractOptions{FileTools: map[string]bool{}}
	for _, ft := range settings.FileTools {
		if name := strings.TrimSpace(ft.Tool); name != "" {
			opts.FileTools[strings.ToLower(name)] = true
		}
	}
	key := strings.TrimSpace(meta.Session)
	if key == "" {
		key = strings.TrimSpace(meta.UserKey)
	}
	s.obsMu.Lock()
	if s.obsCursors == nil {
		s.obsCursors = map[string]int{}
	}
	cursor := s.obsCursors[key]
	s.obsMu.Unlock()

	events, next := ExtractEvents(protocol, parsed, cursor, opts)
	if len(events) == 0 {
		s.obsMu.Lock()
		if len(s.obsCursors) < maxObservationCursors {
			s.obsCursors[key] = next
		}
		s.obsMu.Unlock()
		return 0, nil
	}
	s.obsMu.Lock()
	if len(s.obsCursors) >= maxObservationCursors {
		s.obsCursors = map[string]int{}
	}
	s.obsCursors[key] = next
	s.obsMu.Unlock()
	return s.Ingest(ctx, meta, events)
}
