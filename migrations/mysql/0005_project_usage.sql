CREATE TABLE IF NOT EXISTS project_usage_daily (
  date VARCHAR(10) NOT NULL,
  project VARCHAR(120) NOT NULL,
  profile VARCHAR(120) NOT NULL,
  user_key VARCHAR(160) NOT NULL,
  model VARCHAR(160) NOT NULL,
  requests BIGINT NOT NULL DEFAULT 0,
  input_tokens BIGINT NOT NULL DEFAULT 0,
  output_tokens BIGINT NOT NULL DEFAULT 0,
  cache_creation BIGINT NOT NULL DEFAULT 0,
  cache_read BIGINT NOT NULL DEFAULT 0,
  weighted_tokens BIGINT NOT NULL DEFAULT 0,
  billing_weighted_tokens BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (date, project, profile, user_key, model),
  INDEX idx_project_usage_date (date),
  INDEX idx_project_usage_project (project, date)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
