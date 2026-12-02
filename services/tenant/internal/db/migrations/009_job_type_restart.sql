-- ジョブの種類に restart（利用者の「再起動」。設定を変えずにテナントのコンテナを再起動する）を足す。
-- 並びの末尾に足すだけなので、既存の行の値は変わらない（何度流しても同じ結果になる）
ALTER TABLE jobs MODIFY COLUMN type ENUM('provision','reconfigure','destroy','restart') NOT NULL;
