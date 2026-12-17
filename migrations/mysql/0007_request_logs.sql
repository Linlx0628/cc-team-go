-- Per-request history for both billing modes, plus requested reasoning effort.
ALTER TABLE point_requests ADD COLUMN reasoning_effort TEXT;

CREATE TABLE request_logs (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  `user_key` VARCHAR(64) NOT NULL,
  `day` VARCHAR(64) NOT NULL,
  created_at BIGINT NOT NULL,
  profile TEXT NOT NULL,
  model TEXT,
  protocol TEXT,
  client TEXT,
  turn_kind VARCHAR(32) NOT NULL DEFAULT '',
  points_mode TINYINT NOT NULL DEFAULT 0,
  reasoning_effort VARCHAR(64),
  input_tokens BIGINT NOT NULL DEFAULT 0,
  output_tokens BIGINT NOT NULL DEFAULT 0,
  cache_read_tokens BIGINT NOT NULL DEFAULT 0,
  cache_creation_tokens BIGINT NOT NULL DEFAULT 0,
  weighted_tokens BIGINT NOT NULL DEFAULT 0,
  billing_weighted_tokens BIGINT NOT NULL DEFAULT 0,
  point_rate DOUBLE NOT NULL DEFAULT 0,
  duration_ms BIGINT NOT NULL DEFAULT 0
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

INSERT INTO request_logs
  (`user_key`, `day`, created_at, profile, model, protocol, client, turn_kind,
   points_mode, reasoning_effort, input_tokens, output_tokens,
   cache_read_tokens, cache_creation_tokens, weighted_tokens,
   billing_weighted_tokens, point_rate, duration_ms)
SELECT `user_key`, `day`, created_at, profile, model, protocol, client,
       COALESCE(turn_kind, ''), 1, NULL, input_tokens, output_tokens,
       cache_read_tokens, cache_creation_tokens, weighted_tokens,
       billing_weighted_tokens, point_rate, duration_ms
FROM point_requests ORDER BY id;

CREATE INDEX idx_request_logs_user_id ON request_logs(`user_key`, id DESC);
CREATE INDEX idx_request_logs_day ON request_logs(`day`);
CREATE INDEX idx_request_logs_user_day ON request_logs(`user_key`, `day`, id DESC);
