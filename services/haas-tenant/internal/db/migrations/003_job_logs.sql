-- 構築ジョブのログ（docs/job-log-design.md 2 章）。haas-provisioner が送り、管理者ポータルが読む。
-- seq はジョブの中の通し番号（1 から。haas-tenant がジョブの行ロックを取って振る。ジョブ全体で通し）。
-- attempt はその行を受け取ったときの jobs.attempts（試行の区切り）。行の上限（5000）と上限の知らせの行は試行ごと
CREATE TABLE IF NOT EXISTS job_logs (
  job_id  CHAR(26)      CHARACTER SET ascii NOT NULL,
  seq     INT           NOT NULL,
  attempt INT           NOT NULL,
  ts      DATETIME(3)   NOT NULL,
  stage   VARCHAR(32)   NOT NULL,
  stream  ENUM('step','container') NOT NULL,
  source  VARCHAR(64)   NOT NULL,
  level   ENUM('info','warn','error') NOT NULL,
  message VARCHAR(2000) NOT NULL,
  PRIMARY KEY (job_id, seq),
  KEY idx_job_logs_attempt (job_id, attempt),
  CONSTRAINT fk_job_logs_job FOREIGN KEY (job_id) REFERENCES jobs (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- ジョブの始まり（最初に取り出された時刻）と終わり（succeeded か failed になった時刻）。ログの片付けは finished_at から数える
ALTER TABLE jobs
  ADD COLUMN started_at  DATETIME(6) NULL AFTER run_after,
  ADD COLUMN finished_at DATETIME(6) NULL AFTER started_at,
  ADD INDEX idx_jobs_finished (finished_at);

-- 前からあるジョブ：終わったものは updated_at を、取り出されたことのあるものは履歴 job_started の最初の時刻を入れる
UPDATE jobs SET finished_at = updated_at WHERE status IN ('succeeded','failed') AND finished_at IS NULL;

UPDATE jobs j SET started_at = (
  SELECT MIN(e.created_at) FROM instance_events e
  WHERE e.instance_id = j.instance_id AND e.type = 'job_started'
    AND JSON_UNQUOTE(JSON_EXTRACT(e.detail, '$.job_id')) = j.id
) WHERE j.started_at IS NULL;
