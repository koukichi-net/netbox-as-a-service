-- 文ごとに適用済みを記録する（db.Migrate）。記録の前に落ちた文は次の起動でやり直すので、
-- どの文も「もう一度流すと、すでにある／ないのエラーになるか、何も変わらない」形にする。

-- ジョブの持ち主の確認（claim のたびに発行する乱数）と、再試行の間隔
ALTER TABLE jobs
  ADD COLUMN lease_id  CHAR(32)    CHARACTER SET ascii NULL AFTER worker_id,
  ADD COLUMN run_after DATETIME(6) NOT NULL DEFAULT '1970-01-01 00:00:00' AFTER locked_until;

ALTER TABLE jobs DROP INDEX idx_jobs_claim;

ALTER TABLE jobs ADD INDEX idx_jobs_claim_queued (status, run_after, created_at);

ALTER TABLE jobs ADD INDEX idx_jobs_claim_running (status, locked_until);

-- 利用者や操作者の ID を入れる列は 64 文字にそろえる
ALTER TABLE jobs MODIFY COLUMN worker_id VARCHAR(64) NULL;

ALTER TABLE instance_events MODIFY COLUMN actor_id VARCHAR(64) NULL;

-- 巻き戻し用の変更前のプラグイン、使っている NetBox イメージ、最後に失敗したジョブ
ALTER TABLE instances
  ADD COLUMN previous_plugins   JSON         NULL AFTER plugins,
  ADD COLUMN netbox_image       VARCHAR(255) NULL AFTER netbox_version,
  ADD COLUMN last_failed_job_id CHAR(26)     CHARACTER SET ascii NULL AFTER last_error;

-- すでに failed のインスタンスには、最後に失敗したジョブを埋めておく（再試行の戻り先に使う）
UPDATE instances i SET last_failed_job_id = (
  SELECT j.id FROM jobs j WHERE j.instance_id = i.id AND j.status = 'failed'
  ORDER BY j.created_at DESC, j.id DESC LIMIT 1
) WHERE i.status = 'failed' AND i.last_failed_job_id IS NULL;

-- 全体の上限の検査を直列化するための行
CREATE TABLE IF NOT EXISTS global_locks (
  name VARCHAR(64) CHARACTER SET ascii NOT NULL,
  PRIMARY KEY (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

INSERT IGNORE INTO global_locks (name) VALUES ('capacity');
