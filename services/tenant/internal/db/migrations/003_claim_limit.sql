-- 同時に動かすジョブの数（MAX_RUNNING_JOBS）の検査を直列化するための行と、待ち順の計算に使う索引
INSERT IGNORE INTO global_locks (name) VALUES ('claim');

ALTER TABLE jobs ADD INDEX idx_jobs_status_created (status, created_at, id);
