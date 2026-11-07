-- 0003_review: 代码评审子系统分布式改造（只加不删）
--
-- 旧版（token-monitor）把队列/并发/游标全部放在 Node 进程内存里：重启即丢、多实例互踩、
-- 启动时全表 reapStale 会把其它实例正在跑的任务误杀。本迁移在 0001 的三张旧表上增列，
-- 让 code_review_runs 自己成为持久队列：
--   * lease_owner/lease_until_ms/heartbeat_at_ms —— 任务级租约，只回收过期租约（D-02）
--   * attempt —— 领取次数，便于排查「反复被回收」的任务
--   * cancel_requested —— 取消请求跨进程传递；worker 在心跳里看到后杀本任务进程组
--   * delivery_id —— webhook 幂等键（GitHub/GitLab/Gitee delivery id，重复投递只入队一次）
--   * error_class —— 失败分类（timeout/ocr/git/config/lease ...），老列 error 保持人话
-- 保留旧列名与语义；三张表无外键。

ALTER TABLE code_review_runs ADD COLUMN lease_owner TEXT;
ALTER TABLE code_review_runs ADD COLUMN lease_until_ms INTEGER;
ALTER TABLE code_review_runs ADD COLUMN heartbeat_at_ms INTEGER;
ALTER TABLE code_review_runs ADD COLUMN attempt INTEGER NOT NULL DEFAULT 0;
ALTER TABLE code_review_runs ADD COLUMN cancel_requested INTEGER NOT NULL DEFAULT 0;
ALTER TABLE code_review_runs ADD COLUMN delivery_id TEXT;
ALTER TABLE code_review_runs ADD COLUMN error_class TEXT;

-- 领取候选：按状态过滤、按 id 顺序（最早的先跑）
CREATE INDEX idx_cr_runs_queue ON code_review_runs(status, id);
-- 过期租约回收：status + lease_until_ms
CREATE INDEX idx_cr_runs_lease ON code_review_runs(status, lease_until_ms);
-- webhook 幂等：同一投递只入队一次（NULL 不参与唯一性，SQLite/MySQL/PG 行为一致）
CREATE UNIQUE INDEX uq_cr_runs_delivery ON code_review_runs(delivery_id);
-- 同仓库串行领取时的活跃任务探测
CREATE INDEX idx_cr_runs_repo_status ON code_review_runs(repo_id, status);
