-- 0004_budget_alerts: 离线预算/异常告警历史与去重（P0-2）。
-- 只由 leader 选举的 worker 写入；请求热路径不读写此表。
CREATE TABLE budget_alerts (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL,            -- budget | anomaly
  scope TEXT NOT NULL,           -- member | profile
  target TEXT NOT NULL,
  label TEXT,
  level TEXT NOT NULL,           -- warn | critical | over | anomaly
  threshold INTEGER,             -- percent for budget; multiplier*100 for anomaly
  period_key TEXT NOT NULL,      -- 2026-12 (month) / 2026-12-01 (day)
  used INTEGER NOT NULL,
  limit_tokens INTEGER,
  message TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'open',
  created_at TEXT NOT NULL,
  acked_at TEXT,
  acked_by TEXT
);
CREATE UNIQUE INDEX uq_budget_alerts_dedupe ON budget_alerts(kind, scope, target, period_key, level);
CREATE INDEX idx_budget_alerts_created ON budget_alerts(created_at);
