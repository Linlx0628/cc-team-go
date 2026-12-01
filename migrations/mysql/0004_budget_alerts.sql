-- 0004_budget_alerts: 离线预算/异常告警历史与去重（P0-2）。
CREATE TABLE budget_alerts (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  kind VARCHAR(16) NOT NULL,
  scope VARCHAR(16) NOT NULL,
  target VARCHAR(191) NOT NULL,
  label VARCHAR(191),
  level VARCHAR(16) NOT NULL,
  threshold BIGINT,
  period_key VARCHAR(32) NOT NULL,
  used BIGINT NOT NULL,
  limit_tokens BIGINT,
  message TEXT NOT NULL,
  status VARCHAR(16) NOT NULL DEFAULT 'open',
  created_at VARCHAR(64) NOT NULL,
  acked_at VARCHAR(64),
  acked_by VARCHAR(191)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE UNIQUE INDEX uq_budget_alerts_dedupe ON budget_alerts(kind, scope, target, period_key, level);
CREATE INDEX idx_budget_alerts_created ON budget_alerts(created_at);
