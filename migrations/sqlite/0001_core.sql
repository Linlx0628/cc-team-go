CREATE TABLE users (
  profile TEXT NOT NULL,
  user_key TEXT NOT NULL,
  name TEXT NOT NULL,
  total_input INTEGER DEFAULT 0,
  total_output INTEGER DEFAULT 0,
  total_requests INTEGER DEFAULT 0,
  cache_creation INTEGER DEFAULT 0,
  cache_read INTEGER DEFAULT 0,
  last_active TEXT,
  PRIMARY KEY (profile, user_key)
);
CREATE TABLE usage_daily (
  profile TEXT NOT NULL,
  date TEXT NOT NULL,
  user_key TEXT NOT NULL,
  input_tokens INTEGER DEFAULT 0,
  output_tokens INTEGER DEFAULT 0,
  requests INTEGER DEFAULT 0,
  cache_creation INTEGER DEFAULT 0,
  cache_read INTEGER DEFAULT 0,
  weighted_tokens INTEGER DEFAULT 0,
  billing_weighted_tokens INTEGER,
  PRIMARY KEY (profile, date, user_key)
);
CREATE TABLE usage_daily_model (
  profile TEXT NOT NULL,
  date TEXT NOT NULL,
  user_key TEXT NOT NULL,
  model TEXT NOT NULL,
  input_tokens INTEGER DEFAULT 0,
  output_tokens INTEGER DEFAULT 0,
  requests INTEGER DEFAULT 0,
  weighted_tokens INTEGER DEFAULT 0,
  billing_weighted_tokens INTEGER,
  cache_creation INTEGER DEFAULT 0,
  cache_read INTEGER DEFAULT 0,
  PRIMARY KEY (profile, date, user_key, model)
);
CREATE TABLE usage_daily_hourly (
  profile TEXT NOT NULL,
  date TEXT NOT NULL,
  user_key TEXT NOT NULL,
  hour TEXT NOT NULL,
  requests INTEGER DEFAULT 0,
  input_tokens INTEGER DEFAULT 0,
  output_tokens INTEGER DEFAULT 0,
  cache_creation INTEGER DEFAULT 0,
  cache_read INTEGER DEFAULT 0,
  weighted_tokens INTEGER DEFAULT 0,
  PRIMARY KEY (profile, date, user_key, hour)
);
CREATE TABLE usage_model (
  profile TEXT NOT NULL,
  model TEXT NOT NULL,
  tokens INTEGER DEFAULT 0,
  requests INTEGER DEFAULT 0,
  PRIMARY KEY (profile, model)
);
CREATE TABLE usage_hourly (
  profile TEXT NOT NULL,
  date TEXT NOT NULL,
  hour TEXT NOT NULL,
  requests INTEGER DEFAULT 0,
  input_tokens INTEGER DEFAULT 0,
  output_tokens INTEGER DEFAULT 0,
  cache_creation INTEGER DEFAULT 0,
  cache_read INTEGER DEFAULT 0,
  PRIMARY KEY (profile, date, hour)
);
CREATE TABLE errors (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  profile TEXT NOT NULL,
  time TEXT NOT NULL,
  user_name TEXT,
  user_key TEXT,
  status_code INTEGER,
  error TEXT,
  path TEXT,
  model TEXT
);
CREATE TABLE quota_adjust_history (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_key TEXT NOT NULL,
  user_name TEXT,
  date TEXT NOT NULL,
  old_quota INTEGER,
  new_quota INTEGER,
  hit_rate REAL,
  avg_daily_usage INTEGER,
  auto INTEGER DEFAULT 1,
  time TEXT NOT NULL
);
CREATE TABLE kv_meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE usage_hourly_model (
  profile TEXT NOT NULL,
  date TEXT NOT NULL,
  user_key TEXT NOT NULL,
  hour TEXT NOT NULL,
  model TEXT NOT NULL,
  requests INTEGER DEFAULT 0,
  input_tokens INTEGER DEFAULT 0,
  output_tokens INTEGER DEFAULT 0,
  cache_creation INTEGER DEFAULT 0,
  cache_read INTEGER DEFAULT 0,
  PRIMARY KEY (profile, date, user_key, hour, model)
);
CREATE TABLE audit_log (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  time TEXT NOT NULL,
  actor TEXT NOT NULL,
  action TEXT NOT NULL,
  target TEXT,
  detail TEXT,
  ip TEXT,
  category TEXT NOT NULL DEFAULT 'admin'
);
CREATE TABLE quota_daily_ops (
  pool TEXT NOT NULL,
  user_key TEXT NOT NULL,
  date TEXT NOT NULL,
  bonus INTEGER NOT NULL DEFAULT 0,
  reset_baseline INTEGER NOT NULL DEFAULT 0,
  reset_time TEXT,
  updated_at TEXT,
  PRIMARY KEY (pool, user_key, date)
);
CREATE TABLE check_ins (
  user_key TEXT NOT NULL,
  date TEXT NOT NULL,
  amount INTEGER NOT NULL,
  pools TEXT NOT NULL DEFAULT '[]',
  created_at TEXT,
  PRIMARY KEY (user_key, date)
);
CREATE TABLE quota_requests (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_key TEXT NOT NULL,
  username TEXT,
  reason TEXT,
  amount INTEGER,
  status TEXT NOT NULL DEFAULT 'pending',
  admin_note TEXT,
  created_at TEXT NOT NULL,
  handled_at TEXT,
  pool TEXT
);
CREATE TABLE image_bridge_cache (
  hash TEXT PRIMARY KEY,
  text TEXT NOT NULL,
  ts INTEGER NOT NULL
);
CREATE TABLE tool_events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  time TEXT NOT NULL,
  user_key TEXT NOT NULL,
  user_name TEXT,
  profile TEXT,
  session TEXT,
  tool_id TEXT NOT NULL,
  tool TEXT NOT NULL,
  file_path TEXT,
  ext TEXT,
  lines_add INTEGER DEFAULT 0,
  lines_del INTEGER DEFAULT 0,
  outcome TEXT DEFAULT 'pending',
  error_kind TEXT,
  cmd_class TEXT,
  model TEXT,
  UNIQUE (tool_id)
);
CREATE TABLE production_alerts (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  time TEXT NOT NULL,
  user_key TEXT NOT NULL,
  user_name TEXT,
  kind TEXT NOT NULL,
  detail TEXT,
  seen INTEGER DEFAULT 0
);
CREATE TABLE usage_session (
  profile TEXT NOT NULL,
  user_key TEXT NOT NULL,
  session TEXT NOT NULL,
  date TEXT NOT NULL,
  first_seen TEXT NOT NULL,
  last_seen TEXT NOT NULL,
  input_tokens INTEGER DEFAULT 0,
  output_tokens INTEGER DEFAULT 0,
  requests INTEGER DEFAULT 0,
  cache_creation INTEGER DEFAULT 0,
  cache_read INTEGER DEFAULT 0,
  client TEXT,
  PRIMARY KEY (profile, user_key, session, date)
);
CREATE TABLE usage_daily_client (
  profile TEXT NOT NULL,
  date TEXT NOT NULL,
  user_key TEXT NOT NULL,
  client TEXT NOT NULL,
  input_tokens INTEGER DEFAULT 0,
  output_tokens INTEGER DEFAULT 0,
  requests INTEGER DEFAULT 0,
  weighted_tokens INTEGER DEFAULT 0,
  PRIMARY KEY (profile, date, user_key, client)
);
CREATE TABLE code_review_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  repo_id TEXT NOT NULL,
  repo_name TEXT NOT NULL,
  trigger TEXT NOT NULL,
  actor TEXT,
  branch TEXT,
  from_commit TEXT,
  to_commit TEXT,
  range_mode TEXT,
  status TEXT NOT NULL,
  exit_code INTEGER,
  error TEXT,
  note TEXT,
  files_reviewed INTEGER DEFAULT 0,
  comments_count INTEGER DEFAULT 0,
  input_tokens INTEGER DEFAULT 0,
  output_tokens INTEGER DEFAULT 0,
  cache_read_tokens INTEGER DEFAULT 0,
  cache_write_tokens INTEGER DEFAULT 0,
  elapsed_ms INTEGER,
  attributed_requests INTEGER DEFAULT 0,
  attributed_input INTEGER DEFAULT 0,
  attributed_output INTEGER DEFAULT 0,
  ocr_model TEXT,
  ocr_provider TEXT,
  session_id TEXT,
  warnings_json TEXT,
  raw_path TEXT,
  cursor_advanced INTEGER DEFAULT 0,
  notified INTEGER DEFAULT 0,
  created_at TEXT NOT NULL,
  started_at TEXT,
  finished_at TEXT,
  files_json TEXT,
  tool_calls_json TEXT,
  author_name TEXT,
  author_email TEXT,
  pusher_email TEXT,
  resolved INTEGER DEFAULT 0,
  resolved_at TEXT,
  resolved_by TEXT,
  commits_json TEXT,
  range_source TEXT,
  range_note TEXT,
  commits_count INTEGER DEFAULT 0,
  standard_version TEXT,
  dropped_comments INTEGER DEFAULT 0,
  unreviewed_count INTEGER DEFAULT 0,
  coverage_json TEXT,
  auto_resume_json TEXT
);
CREATE TABLE code_review_comments (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id INTEGER NOT NULL,
  repo_id TEXT NOT NULL,
  idx INTEGER NOT NULL,
  path TEXT NOT NULL,
  start_line INTEGER,
  end_line INTEGER,
  content TEXT,
  existing_code TEXT,
  suggestion_code TEXT,
  thinking TEXT,
  truncated INTEGER DEFAULT 0,
  dismissed INTEGER DEFAULT 0,
  dismissed_at TEXT,
  dismissed_by TEXT,
  dismiss_reason TEXT
);
CREATE TABLE member_notify (
  user_key TEXT PRIMARY KEY,
  enabled INTEGER DEFAULT 1,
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
  id INTEGER PRIMARY KEY AUTOINCREMENT,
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
  notification_id INTEGER NOT NULL,
  user_key TEXT NOT NULL,
  read_at TEXT NOT NULL,
  PRIMARY KEY (notification_id, user_key)
);
CREATE TABLE code_review_repo_state (
  repo_id TEXT NOT NULL,
  branch TEXT NOT NULL DEFAULT '',
  last_commit TEXT,
  last_run_id INTEGER,
  last_run_at TEXT,
  last_status TEXT,
  consecutive_failures INTEGER DEFAULT 0,
  queued_at TEXT,
  updated_at TEXT,
  PRIMARY KEY (repo_id, branch)
);
CREATE TABLE member_profile_preference (
  user_key TEXT PRIMARY KEY,
  preferred_anthropic TEXT,
  preferred_responses TEXT,
  updated_at INTEGER NOT NULL
);
CREATE TABLE point_usage (
  user_key TEXT NOT NULL,
  granularity TEXT NOT NULL,
  bucket_start TEXT NOT NULL,
  billing_weighted_tokens INTEGER NOT NULL DEFAULT 0,
  requests INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (user_key, granularity, bucket_start)
);
CREATE TABLE point_check_ins (
  user_key TEXT NOT NULL,
  date TEXT NOT NULL,
  points INTEGER NOT NULL,
  billing_weighted_tokens INTEGER NOT NULL,
  created_at TEXT,
  PRIMARY KEY (user_key, date)
);
CREATE TABLE point_requests (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_key TEXT NOT NULL,
  day TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  profile TEXT NOT NULL,
  model TEXT,
  protocol TEXT,
  client TEXT,
  input_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
  weighted_tokens INTEGER NOT NULL DEFAULT 0,
  billing_weighted_tokens INTEGER NOT NULL DEFAULT 0,
  point_rate REAL NOT NULL DEFAULT 1,
  turn_kind TEXT NOT NULL DEFAULT ''
);
CREATE TABLE point_grants (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_key TEXT NOT NULL,
  points INTEGER NOT NULL,
  starts_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  note TEXT,
  created_at TEXT NOT NULL,
  created_by TEXT,
  revoked_at TEXT
);
CREATE TABLE point_period_ops (
  user_key TEXT NOT NULL,
  period_start TEXT NOT NULL,
  reset_baseline_weighted INTEGER NOT NULL DEFAULT 0,
  reset_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (user_key, period_start)
);
CREATE TABLE concurrency_minute (
  minute INTEGER PRIMARY KEY,
  active_ms INTEGER NOT NULL DEFAULT 0,
  peak INTEGER NOT NULL DEFAULT 0,
  requests INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE admin_sessions (
  token TEXT PRIMARY KEY,
  username TEXT NOT NULL,
  csrf_secret TEXT NOT NULL,
  ip TEXT,
  user_agent TEXT,
  created_at TEXT NOT NULL,
  last_seen_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  revoked_at TEXT
);
CREATE TABLE idempotency_keys (
  idem_key TEXT PRIMARY KEY,
  scope TEXT NOT NULL,
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL
);
CREATE TABLE export_jobs (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  status TEXT NOT NULL,
  params_json TEXT NOT NULL DEFAULT '{}',
  file_path TEXT,
  file_name TEXT,
  size INTEGER DEFAULT 0,
  error TEXT,
  created_by TEXT,
  created_at TEXT NOT NULL,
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
CREATE INDEX idx_cr_comments_path ON code_review_comments(repo_id, path, id DESC);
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
