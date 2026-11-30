-- 設定の変更と修復の reconfigure を最後に受け付けた時刻（SETTINGS_MIN_INTERVAL の間隔の検査に使う）。
-- 001 を適用済みの DB にも足せるよう、別のマイグレーションにする。
ALTER TABLE instances ADD COLUMN settings_changed_at DATETIME(6) NULL AFTER last_rollback_at;
