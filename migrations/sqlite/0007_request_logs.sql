-- Per-request history for both billing modes, plus requested reasoning effort.
-- point_requests stays the points-billing ledger; request_logs is the unified
-- personal request history and is backfilled from existing point requests.

ALTER TABLE point_requests ADD COLUMN reasoning_effort TEXT;

CREATE TABLE request_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_key TEXT NOT NULL,
  day TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  profile TEXT NOT NULL,
  model TEXT,
  protocol TEXT,
  client TEXT,
  turn_kind TEXT NOT NULL DEFAULT '',
  points_mode INTEGER NOT NULL DEFAULT 0,
  reasoning_effort TEXT,
  input_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
  weighted_tokens INTEGER NOT NULL DEFAULT 0,
  billing_weighted_tokens INTEGER NOT NULL DEFAULT 0,
  point_rate REAL NOT NULL DEFAULT 0,
  duration_ms INTEGER NOT NULL DEFAULT 0
);

INSERT INTO request_logs
  (user_key, day, created_at, profile, model, protocol, client, turn_kind,
   points_mode, reasoning_effort, input_tokens, output_tokens,
   cache_read_tokens, cache_creation_tokens, weighted_tokens,
   billing_weighted_tokens, point_rate, duration_ms)
SELECT user_key, day, created_at, profile, model, protocol, client,
       COALESCE(turn_kind, ''), 1, NULL, input_tokens, output_tokens,
       cache_read_tokens, cache_creation_tokens, weighted_tokens,
       billing_weighted_tokens, point_rate, duration_ms
FROM point_requests ORDER BY id;

CREATE INDEX idx_request_logs_user_id ON request_logs(user_key, id DESC);
CREATE INDEX idx_request_logs_day ON request_logs(day);
CREATE INDEX idx_request_logs_user_day ON request_logs(user_key, day, id DESC);
