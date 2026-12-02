-- Request latency for points-billed requests. Existing rows are 0 (unknown).
ALTER TABLE point_requests ADD COLUMN duration_ms INTEGER NOT NULL DEFAULT 0;
