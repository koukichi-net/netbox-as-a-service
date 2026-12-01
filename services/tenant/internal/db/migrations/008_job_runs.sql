-- ジョブを何回実行したか（claim のたびに 1 増やし、release でも戻さない）。job_logs.attempt にはこの値を入れ、
-- 行の上限（5000）と画面の区切りを実行ごとにする（docs/job-log-design.md 2 章）。
-- attempts（再試行の判定と画面の「N 回目」。release で 1 戻す）とは別に持つ
ALTER TABLE jobs ADD COLUMN runs INT NOT NULL DEFAULT 0 AFTER attempts;

-- 前からあるジョブは attempts で埋める（それまでのログの attempt も attempts の値なので、そろう）
UPDATE jobs SET runs = attempts WHERE runs = 0 AND attempts > 0;
