-- 有効期限（INSTANCE_TTL_DAYS、延長は EXTEND_DAYS）と期限の通知、期限切れによる削除の記録
ALTER TABLE instances
  ADD COLUMN expires_at          DATETIME(6) NULL AFTER last_failed_job_id,
  ADD COLUMN expiry_notice_stage INT         NOT NULL DEFAULT 0 AFTER expires_at,
  ADD COLUMN delete_reason       VARCHAR(16) CHARACTER SET ascii NULL AFTER expiry_notice_stage;

ALTER TABLE instances ADD INDEX idx_instances_status_expires (status, expires_at);

-- すでに構築済みのインスタンスに期限を入れる：最初に稼働した時刻（成功した provision ジョブのうち最も古いものの
-- updated_at。なければ created_at）+ 60 日。ただし、この変更を入れた直後に消えないよう、今から 30 日より前にはしない。
-- failed と deleting は、provision が一度成功したもの（稼働したことがあるもの）だけ。
UPDATE instances i SET expires_at = GREATEST(
  COALESCE((SELECT MIN(j.updated_at) FROM jobs j WHERE j.instance_id = i.id AND j.type = 'provision' AND j.status = 'succeeded'),
           i.created_at) + INTERVAL 60 DAY,
  UTC_TIMESTAMP(6) + INTERVAL 30 DAY
) WHERE i.expires_at IS NULL AND (
  i.status IN ('running','updating')
  OR (i.status IN ('failed','deleting') AND EXISTS (
    SELECT 1 FROM jobs j2 WHERE j2.instance_id = i.id AND j2.type = 'provision' AND j2.status = 'succeeded'))
);
