-- 削除の理由（user / admin / expired / withdrawn）と、reconfigure を最後に巻き戻した時刻
ALTER TABLE instances ADD COLUMN last_rollback_at DATETIME(6) NULL AFTER delete_reason;

-- 削除中・削除済みで理由のないもの：利用者・管理者の削除依頼（delete_requested）の役割、
-- pending / rejected からその場で消したもの（deleted の from）は withdrawn
UPDATE instances i SET delete_reason = COALESCE(
  (SELECT e.actor_role FROM instance_events e
    WHERE e.instance_id = i.id AND e.type = 'delete_requested' AND e.actor_role IN ('user','admin')
    ORDER BY e.created_at DESC, e.id DESC LIMIT 1),
  (SELECT 'withdrawn' FROM instance_events e
    WHERE e.instance_id = i.id AND e.type = 'deleted'
      AND JSON_UNQUOTE(JSON_EXTRACT(e.detail, '$.from')) IN ('pending','rejected') LIMIT 1)
) WHERE i.status IN ('deleting','deleted') AND i.delete_reason IS NULL;
