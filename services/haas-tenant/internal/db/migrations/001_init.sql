-- haas-tenant の表（haas-design.md 4 章と 5.1）。NaaS の tenant の 001〜006 をまとめ、NetBox に固有の列を HaaS のものに替えた。
-- 文ごとに適用済みを記録する（db.Migrate）。記録の前に落ちた文は次の起動でやり直すので、
-- どの文も「もう一度流すと、すでにある／ないのエラーになるか、何も変わらない」形にする。

CREATE TABLE IF NOT EXISTS instances (
  id                 CHAR(26)     CHARACTER SET ascii NOT NULL,
  headscale_id       VARCHAR(30)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  owner_id           VARCHAR(64)  NOT NULL,
  owner_email        VARCHAR(254) NOT NULL,
  owner_name         VARCHAR(200) NOT NULL,
  status             ENUM('pending','approved','provisioning','running','updating','failed','rejected','deleting','deleted') NOT NULL,
  -- 利用者の設定（settings。クライアントシークレットは入れない）と、変更前の設定（reconfigure の巻き戻し用。変更中でなければ NULL）
  settings           JSON         NOT NULL,
  previous_settings  JSON         NULL,
  -- OIDC のクライアントシークレット（DATA_KEY_FILE の鍵で AES-GCM）。previous_ は変更前の値（巻き戻し用）
  oidc_client_secret_enc          VARBINARY(4200) NULL,
  previous_oidc_client_secret_enc VARBINARY(4200) NULL,
  note               TEXT         NOT NULL,
  reject_reason      TEXT         NULL,
  headscale_version  VARCHAR(64)  NULL,
  headscale_image    VARCHAR(255) NULL,
  -- 運営用の Headscale の API キー（暗号化）と、その接頭辞（haas-control が一覧から隠すため）
  api_key_enc        VARBINARY(600) NULL,
  api_key_prefix     VARCHAR(64)  CHARACTER SET ascii NULL,
  last_error         TEXT         NULL,
  last_failed_job_id CHAR(26)     CHARACTER SET ascii NULL,
  -- 有効期限、送った期限の通知（残り日数のしきい値。0 は未通知）、削除の理由、reconfigure を最後に巻き戻した時刻
  expires_at          DATETIME(6) NULL,
  expiry_notice_stage INT         NOT NULL DEFAULT 0,
  delete_reason       VARCHAR(16) CHARACTER SET ascii NULL,
  last_rollback_at    DATETIME(6) NULL,
  approved_by        VARCHAR(64)  NULL,
  created_at         DATETIME(6)  NOT NULL,
  updated_at         DATETIME(6)  NOT NULL,
  deleted_at         DATETIME(6)  NULL,
  -- 削除済みでない行だけが値を持つ。NULL はユニーク索引で重複を許されるので、
  -- 「削除済みでない headscale_id が一意」を DB 側で保証できる
  active_headscale_id VARCHAR(30) CHARACTER SET ascii COLLATE ascii_bin
    GENERATED ALWAYS AS (IF(status = 'deleted', NULL, headscale_id)) STORED,
  PRIMARY KEY (id),
  UNIQUE KEY uq_instances_active_headscale_id (active_headscale_id),
  KEY idx_instances_owner_status (owner_id, status),
  KEY idx_instances_status_created (status, created_at),
  KEY idx_instances_headscale_id (headscale_id),
  KEY idx_instances_status_expires (status, expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS jobs (
  id           CHAR(26)     CHARACTER SET ascii NOT NULL,
  instance_id  CHAR(26)     CHARACTER SET ascii NOT NULL,
  type         ENUM('provision','reconfigure','destroy') NOT NULL,
  status       ENUM('queued','running','succeeded','failed') NOT NULL,
  attempts     INT          NOT NULL DEFAULT 0,
  worker_id    VARCHAR(64)  NULL,
  -- ジョブの持ち主の確認（claim のたびに発行する乱数）と、再試行の間隔
  lease_id     CHAR(32)     CHARACTER SET ascii NULL,
  locked_until DATETIME(6)  NULL,
  run_after    DATETIME(6)  NOT NULL DEFAULT '1970-01-01 00:00:00',
  error        TEXT         NULL,
  created_at   DATETIME(6)  NOT NULL,
  updated_at   DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_jobs_claim_queued (status, run_after, created_at),
  KEY idx_jobs_claim_running (status, locked_until),
  KEY idx_jobs_status_created (status, created_at, id),
  KEY idx_jobs_instance (instance_id, created_at),
  CONSTRAINT fk_jobs_instance FOREIGN KEY (instance_id) REFERENCES instances (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS instance_events (
  id          CHAR(26)     CHARACTER SET ascii NOT NULL,
  instance_id CHAR(26)     CHARACTER SET ascii NOT NULL,
  actor_id    VARCHAR(64)  NULL,
  actor_role  VARCHAR(16)  NOT NULL,
  type        VARCHAR(32)  NOT NULL,
  detail      JSON         NULL,
  created_at  DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_events_instance (instance_id, created_at, id),
  CONSTRAINT fk_events_instance FOREIGN KEY (instance_id) REFERENCES instances (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- 利用上限の検査を利用者ごとに直列化するための行（申請の同時実行で上限を超えないようにする）
CREATE TABLE IF NOT EXISTS owner_locks (
  owner_id VARCHAR(64) NOT NULL,
  PRIMARY KEY (owner_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- notifier へのメール依頼の送信待ち（状態の変更と同じトランザクションで積み、後から送る）
CREATE TABLE IF NOT EXISTS outbox (
  id              CHAR(26)     CHARACTER SET ascii NOT NULL,
  idempotency_key VARCHAR(191) CHARACTER SET ascii NOT NULL,
  template        VARCHAR(64)  NOT NULL,
  to_addr         VARCHAR(254) NOT NULL,
  data            JSON         NOT NULL,
  attempts        INT          NOT NULL DEFAULT 0,
  next_attempt_at DATETIME(6)  NOT NULL,
  sent_at         DATETIME(6)  NULL,
  last_error      TEXT         NULL,
  created_at      DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_outbox_idempotency_key (idempotency_key),
  KEY idx_outbox_due (sent_at, next_attempt_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- 全体の上限の検査（capacity）と、同時に動かすジョブの数の検査（claim）を直列化するための行
CREATE TABLE IF NOT EXISTS global_locks (
  name VARCHAR(64) CHARACTER SET ascii NOT NULL,
  PRIMARY KEY (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

INSERT IGNORE INTO global_locks (name) VALUES ('capacity'), ('claim');
