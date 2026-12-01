-- P0-3 cost attribution: per-project token usage aggregated from the
-- X-CC-Project request header. Rows are upserted by the async store writer in
-- the same transaction as usage batches, so there is no per-request write.
CREATE TABLE IF NOT EXISTS project_usage_daily (
  date TEXT NOT NULL,
  project TEXT NOT NULL,
  profile TEXT NOT NULL,
  user_key TEXT NOT NULL,
  model TEXT NOT NULL,
  requests INTEGER NOT NULL DEFAULT 0,
  input_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  cache_creation INTEGER NOT NULL DEFAULT 0,
  cache_read INTEGER NOT NULL DEFAULT 0,
  weighted_tokens INTEGER NOT NULL DEFAULT 0,
  billing_weighted_tokens INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (date, project, profile, user_key, model)
);
CREATE INDEX IF NOT EXISTS idx_project_usage_date ON project_usage_daily(date);
CREATE INDEX IF NOT EXISTS idx_project_usage_project ON project_usage_daily(project, date);
