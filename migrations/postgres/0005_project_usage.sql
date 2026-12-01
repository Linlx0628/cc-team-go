CREATE TABLE IF NOT EXISTS project_usage_daily (
  date TEXT NOT NULL,
  project TEXT NOT NULL,
  profile TEXT NOT NULL,
  user_key TEXT NOT NULL,
  model TEXT NOT NULL,
  requests BIGINT NOT NULL DEFAULT 0,
  input_tokens BIGINT NOT NULL DEFAULT 0,
  output_tokens BIGINT NOT NULL DEFAULT 0,
  cache_creation BIGINT NOT NULL DEFAULT 0,
  cache_read BIGINT NOT NULL DEFAULT 0,
  weighted_tokens BIGINT NOT NULL DEFAULT 0,
  billing_weighted_tokens BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (date, project, profile, user_key, model)
);
CREATE INDEX IF NOT EXISTS idx_project_usage_date ON project_usage_daily(date);
CREATE INDEX IF NOT EXISTS idx_project_usage_project ON project_usage_daily(project, date);
