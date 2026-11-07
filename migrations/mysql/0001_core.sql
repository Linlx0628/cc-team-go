CREATE TABLE users (
  profile VARCHAR(191) NOT NULL,
  user_key VARCHAR(191) NOT NULL,
  name TEXT NOT NULL,
  total_input BIGINT DEFAULT 0,
  total_output BIGINT DEFAULT 0,
  total_requests BIGINT DEFAULT 0,
  cache_creation BIGINT DEFAULT 0,
  cache_read BIGINT DEFAULT 0,
  last_active TEXT,
  PRIMARY KEY (profile, user_key)
);
CREATE TABLE usage_daily (
  profile VARCHAR(191) NOT NULL,
  date VARCHAR(191) NOT NULL,
  user_key VARCHAR(191) NOT NULL,
  input_tokens BIGINT DEFAULT 0,
  output_tokens BIGINT DEFAULT 0,
  requests BIGINT DEFAULT 0,
  cache_creation BIGINT DEFAULT 0,
  cache_read BIGINT DEFAULT 0,
  weighted_tokens BIGINT DEFAULT 0,
  billing_weighted_tokens BIGINT,
  PRIMARY KEY (profile, date, user_key)
);
CREATE TABLE usage_daily_model (
  profile VARCHAR(191) NOT NULL,
  date VARCHAR(191) NOT NULL,
  user_key VARCHAR(191) NOT NULL,
  model VARCHAR(191) NOT NULL,
  input_tokens BIGINT DEFAULT 0,
  output_tokens BIGINT DEFAULT 0,
  requests BIGINT DEFAULT 0,
  weighted_tokens BIGINT DEFAULT 0,
  billing_weighted_tokens BIGINT,
  cache_creation BIGINT DEFAULT 0,
  cache_read BIGINT DEFAULT 0,
  PRIMARY KEY (profile, date, user_key, model)
);
CREATE TABLE usage_daily_hourly (
  profile VARCHAR(191) NOT NULL,
  date VARCHAR(191) NOT NULL,
  user_key VARCHAR(191) NOT NULL,
  hour VARCHAR(191) NOT NULL,
  requests BIGINT DEFAULT 0,
  input_tokens BIGINT DEFAULT 0,
  output_tokens BIGINT DEFAULT 0,
  cache_creation BIGINT DEFAULT 0,
  cache_read BIGINT DEFAULT 0,
  weighted_tokens BIGINT DEFAULT 0,
  PRIMARY KEY (profile, date, user_key, hour)
);
CREATE TABLE usage_model (
  profile VARCHAR(191) NOT NULL,
  model VARCHAR(191) NOT NULL,
  tokens BIGINT DEFAULT 0,
  requests BIGINT DEFAULT 0,
  PRIMARY KEY (profile, model)
);
CREATE TABLE usage_hourly (
  profile VARCHAR(191) NOT NULL,
  date VARCHAR(191) NOT NULL,
  hour VARCHAR(191) NOT NULL,
  requests BIGINT DEFAULT 0,
  input_tokens BIGINT DEFAULT 0,
  output_tokens BIGINT DEFAULT 0,
  cache_creation BIGINT DEFAULT 0,
  cache_read BIGINT DEFAULT 0,
  PRIMARY KEY (profile, date, hour)
);
CREATE TABLE errors (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  `profile` VARCHAR(191) NOT NULL,
  `time` VARCHAR(191) NOT NULL,
  user_name TEXT,
  user_key TEXT,
  status_code BIGINT,
  error TEXT,
  path TEXT,
  model TEXT
);
CREATE TABLE quota_adjust_history (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  user_key TEXT NOT NULL,
  user_name TEXT,
  date TEXT NOT NULL,
  old_quota BIGINT,
  new_quota BIGINT,
  hit_rate DOUBLE,
  avg_daily_usage BIGINT,
  auto BIGINT DEFAULT 1,
  time TEXT NOT NULL
);
CREATE TABLE kv_meta (
  `key` VARCHAR(191) PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE usage_hourly_model (
  profile VARCHAR(191) NOT NULL,
  date VARCHAR(191) NOT NULL,
  user_key VARCHAR(191) NOT NULL,
  hour VARCHAR(191) NOT NULL,
  model VARCHAR(191) NOT NULL,
  requests BIGINT DEFAULT 0,
  input_tokens BIGINT DEFAULT 0,
  output_tokens BIGINT DEFAULT 0,
  cache_creation BIGINT DEFAULT 0,
  cache_read BIGINT DEFAULT 0,
  PRIMARY KEY (profile, date, user_key, hour, model)
);
CREATE TABLE audit_log (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  time VARCHAR(191) NOT NULL,
  actor TEXT NOT NULL,
  action TEXT NOT NULL,
  target TEXT,
  detail TEXT,
  ip TEXT,
  category TEXT NOT NULL DEFAULT 'admin'
);
CREATE TABLE quota_daily_ops (
  pool VARCHAR(191) NOT NULL,
  user_key VARCHAR(191) NOT NULL,
  date VARCHAR(191) NOT NULL,
  bonus BIGINT NOT NULL DEFAULT 0,
  reset_baseline BIGINT NOT NULL DEFAULT 0,
  reset_time TEXT,
  updated_at TEXT,
  PRIMARY KEY (pool, user_key, date)
);
CREATE TABLE check_ins (
  user_key VARCHAR(191) NOT NULL,
  date VARCHAR(191) NOT NULL,
  amount BIGINT NOT NULL,
  pools TEXT NOT NULL DEFAULT '[]',
  created_at TEXT,
  PRIMARY KEY (user_key, date)
);
CREATE TABLE quota_requests (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  `user_key` VARCHAR(191) NOT NULL,
  username TEXT,
  reason TEXT,
  amount BIGINT,
  `status` VARCHAR(191) NOT NULL DEFAULT 'pending',
  admin_note TEXT,
  created_at TEXT NOT NULL,
  handled_at TEXT,
  pool TEXT
);
CREATE TABLE image_bridge_cache (
  hash VARCHAR(191) PRIMARY KEY,
  text TEXT NOT NULL,
  ts BIGINT NOT NULL
);
CREATE TABLE tool_events (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  `time` VARCHAR(191) NOT NULL,
  `user_key` VARCHAR(191) NOT NULL,
  user_name TEXT,
  profile TEXT,
  session TEXT,
  tool_id VARCHAR(191) NOT NULL,
  tool TEXT NOT NULL,
  file_path TEXT,
  ext TEXT,
  lines_add BIGINT DEFAULT 0,
  lines_del BIGINT DEFAULT 0,
  outcome TEXT DEFAULT 'pending',
  error_kind TEXT,
  cmd_class TEXT,
  model TEXT,
  UNIQUE (tool_id)
);
CREATE TABLE production_alerts (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  `time` VARCHAR(191) NOT NULL,
  user_key TEXT NOT NULL,
  user_name TEXT,
  kind TEXT NOT NULL,
  detail TEXT,
  seen BIGINT DEFAULT 0
);
CREATE TABLE usage_session (
  profile VARCHAR(191) NOT NULL,
  user_key VARCHAR(191) NOT NULL,
  session VARCHAR(191) NOT NULL,
  date VARCHAR(191) NOT NULL,
  first_seen TEXT NOT NULL,
  last_seen TEXT NOT NULL,
  input_tokens BIGINT DEFAULT 0,
  output_tokens BIGINT DEFAULT 0,
  requests BIGINT DEFAULT 0,
  cache_creation BIGINT DEFAULT 0,
  cache_read BIGINT DEFAULT 0,
  client TEXT,
  PRIMARY KEY (profile, user_key, session, date)
);
CREATE TABLE usage_daily_client (
  profile VARCHAR(191) NOT NULL,
  date VARCHAR(191) NOT NULL,
  user_key VARCHAR(191) NOT NULL,
  client VARCHAR(191) NOT NULL,
  input_tokens BIGINT DEFAULT 0,
  output_tokens BIGINT DEFAULT 0,
  requests BIGINT DEFAULT 0,
  weighted_tokens BIGINT DEFAULT 0,
  PRIMARY KEY (profile, date, user_key, client)
);
CREATE TABLE code_review_runs (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  `repo_id` VARCHAR(191) NOT NULL,
  repo_name TEXT NOT NULL,
  `trigger` TEXT NOT NULL,
  actor TEXT,
  branch TEXT,
  from_commit TEXT,
  to_commit TEXT,
  range_mode TEXT,
  status TEXT NOT NULL,
  exit_code BIGINT,
  error TEXT,
  note TEXT,
  files_reviewed BIGINT DEFAULT 0,
  comments_count BIGINT DEFAULT 0,
  input_tokens BIGINT DEFAULT 0,
  output_tokens BIGINT DEFAULT 0,
  cache_read_tokens BIGINT DEFAULT 0,
  cache_write_tokens BIGINT DEFAULT 0,
  elapsed_ms BIGINT,
  attributed_requests BIGINT DEFAULT 0,
  attributed_input BIGINT DEFAULT 0,
  attributed_output BIGINT DEFAULT 0,
  ocr_model TEXT,
  ocr_provider TEXT,
  session_id TEXT,
  warnings_json TEXT,
  raw_path TEXT,
  cursor_advanced BIGINT DEFAULT 0,
  notified BIGINT DEFAULT 0,
  created_at VARCHAR(191) NOT NULL,
  started_at TEXT,
  finished_at TEXT,
  files_json TEXT,
  tool_calls_json TEXT,
  author_name TEXT,
  author_email TEXT,
  pusher_email TEXT,
  resolved BIGINT DEFAULT 0,
  resolved_at TEXT,
  resolved_by TEXT,
  commits_json TEXT,
  range_source TEXT,
  range_note TEXT,
  commits_count BIGINT DEFAULT 0,
  standard_version TEXT,
  dropped_comments BIGINT DEFAULT 0,
  unreviewed_count BIGINT DEFAULT 0,
  coverage_json TEXT,
  auto_resume_json TEXT
);
CREATE TABLE code_review_comments (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  run_id BIGINT NOT NULL,
  `repo_id` VARCHAR(191) NOT NULL,
  idx BIGINT NOT NULL,
  `path` VARCHAR(191) NOT NULL,
  start_line BIGINT,
  end_line BIGINT,
  content TEXT,
  existing_code TEXT,
  suggestion_code TEXT,
  thinking TEXT,
  truncated BIGINT DEFAULT 0,
  dismissed BIGINT DEFAULT 0,
  dismissed_at TEXT,
  dismissed_by TEXT,
  dismiss_reason TEXT
);
CREATE TABLE member_notify (
  user_key VARCHAR(191) PRIMARY KEY,
  enabled BIGINT DEFAULT 1,
  feishu_webhook TEXT,
  dingtalk_webhook TEXT,
  wecom_webhook TEXT,
  serverchan_send_key TEXT,
  bark_device_key TEXT,
  bark_server TEXT,
  email TEXT,
  last_seen_review_at TEXT,
  updated_at TEXT
);
CREATE TABLE notifications (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  title TEXT NOT NULL,
  content TEXT NOT NULL,
  target_type TEXT NOT NULL DEFAULT 'all',
  target_keys TEXT NOT NULL DEFAULT '[]',
  status TEXT NOT NULL DEFAULT 'draft',
  created_at TEXT NOT NULL,
  published_at TEXT,
  created_by TEXT,
  notice_type TEXT NOT NULL DEFAULT 'notice'
);
CREATE TABLE notification_reads (
  notification_id BIGINT NOT NULL,
  user_key VARCHAR(191) NOT NULL,
  read_at TEXT NOT NULL,
  PRIMARY KEY (notification_id, user_key)
);
CREATE TABLE code_review_repo_state (
  repo_id VARCHAR(191) NOT NULL,
  branch VARCHAR(191) NOT NULL DEFAULT '',
  last_commit TEXT,
  last_run_id BIGINT,
  last_run_at TEXT,
  last_status TEXT,
  consecutive_failures BIGINT DEFAULT 0,
  queued_at TEXT,
  updated_at TEXT,
  PRIMARY KEY (repo_id, branch)
);
CREATE TABLE member_profile_preference (
  user_key VARCHAR(191) PRIMARY KEY,
  preferred_anthropic TEXT,
  preferred_responses TEXT,
  updated_at BIGINT NOT NULL
);
CREATE TABLE point_usage (
  user_key VARCHAR(191) NOT NULL,
  granularity VARCHAR(191) NOT NULL,
  bucket_start VARCHAR(191) NOT NULL,
  billing_weighted_tokens BIGINT NOT NULL DEFAULT 0,
  requests BIGINT NOT NULL DEFAULT 0,
  updated_at BIGINT NOT NULL,
  PRIMARY KEY (user_key, granularity, bucket_start)
);
CREATE TABLE point_check_ins (
  user_key VARCHAR(191) NOT NULL,
  date VARCHAR(191) NOT NULL,
  points BIGINT NOT NULL,
  billing_weighted_tokens BIGINT NOT NULL,
  created_at TEXT,
  PRIMARY KEY (user_key, date)
);
CREATE TABLE point_requests (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  `user_key` VARCHAR(191) NOT NULL,
  `day` VARCHAR(191) NOT NULL,
  created_at BIGINT NOT NULL,
  profile TEXT NOT NULL,
  model TEXT,
  protocol TEXT,
  client TEXT,
  input_tokens BIGINT NOT NULL DEFAULT 0,
  output_tokens BIGINT NOT NULL DEFAULT 0,
  cache_read_tokens BIGINT NOT NULL DEFAULT 0,
  cache_creation_tokens BIGINT NOT NULL DEFAULT 0,
  weighted_tokens BIGINT NOT NULL DEFAULT 0,
  billing_weighted_tokens BIGINT NOT NULL DEFAULT 0,
  point_rate DOUBLE NOT NULL DEFAULT 1,
  turn_kind TEXT NOT NULL DEFAULT ''
);
CREATE TABLE point_grants (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  `user_key` VARCHAR(191) NOT NULL,
  points BIGINT NOT NULL,
  starts_at TEXT NOT NULL,
  `expires_at` VARCHAR(191) NOT NULL,
  note TEXT,
  created_at TEXT NOT NULL,
  created_by TEXT,
  revoked_at TEXT
);
CREATE TABLE point_period_ops (
  user_key VARCHAR(191) NOT NULL,
  period_start VARCHAR(191) NOT NULL,
  reset_baseline_weighted BIGINT NOT NULL DEFAULT 0,
  reset_at BIGINT NOT NULL,
  updated_at BIGINT NOT NULL,
  PRIMARY KEY (user_key, period_start)
);
CREATE TABLE concurrency_minute (
  minute BIGINT PRIMARY KEY,
  active_ms BIGINT NOT NULL DEFAULT 0,
  peak BIGINT NOT NULL DEFAULT 0,
  requests BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE admin_sessions (
  token VARCHAR(191) PRIMARY KEY,
  username TEXT NOT NULL,
  csrf_secret TEXT NOT NULL,
  ip TEXT,
  user_agent TEXT,
  created_at TEXT NOT NULL,
  last_seen_at TEXT NOT NULL,
  `expires_at` VARCHAR(191) NOT NULL,
  revoked_at TEXT
);
CREATE TABLE idempotency_keys (
  idem_key VARCHAR(191) PRIMARY KEY,
  scope TEXT NOT NULL,
  created_at TEXT NOT NULL,
  `expires_at` VARCHAR(191) NOT NULL
);
CREATE TABLE export_jobs (
  id VARCHAR(191) PRIMARY KEY,
  kind TEXT NOT NULL,
  `status` VARCHAR(191) NOT NULL,
  params_json TEXT NOT NULL DEFAULT '{}',
  file_path TEXT,
  file_name TEXT,
  size BIGINT DEFAULT 0,
  error TEXT,
  created_by TEXT,
  `created_at` VARCHAR(191) NOT NULL,
  started_at TEXT,
  finished_at TEXT
);

CREATE INDEX idx_errors_profile_time ON errors(profile, time);
CREATE INDEX idx_audit_time ON audit_log(time);
CREATE INDEX idx_quota_requests_user ON quota_requests(user_key, id);
CREATE INDEX idx_quota_requests_status ON quota_requests(status, id);
CREATE INDEX idx_usage_hourly_model_date ON usage_hourly_model(date);
CREATE INDEX idx_usage_daily_model_date ON usage_daily_model(date);
CREATE INDEX idx_tool_events_user_time ON tool_events(user_key, time);
CREATE INDEX idx_tool_events_time ON tool_events(time);
CREATE INDEX idx_prod_alerts_time ON production_alerts(time);
CREATE INDEX idx_usage_session_user_date ON usage_session(user_key, date);
CREATE INDEX idx_usage_session_date ON usage_session(date);
CREATE INDEX idx_usage_daily_client_date ON usage_daily_client(date);
CREATE INDEX idx_cr_runs_repo ON code_review_runs(repo_id, id DESC);
CREATE INDEX idx_cr_runs_created ON code_review_runs(created_at);
CREATE INDEX idx_cr_comments_run ON code_review_comments(run_id, idx);
CREATE INDEX idx_cr_comments_path ON code_review_comments(repo_id, path(191), id DESC);
CREATE INDEX idx_usage_daily_user_date ON usage_daily(user_key, date);
CREATE INDEX idx_point_usage_bucket ON point_usage(granularity, bucket_start, user_key);
CREATE INDEX idx_point_requests_user_id ON point_requests(user_key, id DESC);
CREATE INDEX idx_point_requests_day ON point_requests(day);
CREATE INDEX idx_point_requests_user_day ON point_requests(user_key, day, id DESC);
CREATE INDEX idx_point_grants_user ON point_grants(user_key, expires_at);
CREATE INDEX idx_usage_daily_user_profile_date ON usage_daily(user_key, profile, date);
CREATE INDEX idx_admin_sessions_expires ON admin_sessions(expires_at);
CREATE INDEX idx_export_jobs_created ON export_jobs(created_at);
CREATE INDEX idx_export_jobs_status ON export_jobs(status, created_at);
CREATE INDEX idx_idempotency_expires ON idempotency_keys(expires_at);
