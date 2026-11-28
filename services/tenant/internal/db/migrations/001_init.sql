CREATE TABLE IF NOT EXISTS instances (
  id             CHAR(26)     CHARACTER SET ascii NOT NULL,
  netbox_id      VARCHAR(30)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  owner_id       VARCHAR(64)  NOT NULL,
  owner_email    VARCHAR(254) NOT NULL,
  owner_name     VARCHAR(200) NOT NULL,
  status         ENUM('pending','approved','provisioning','running','updating','failed','rejected','deleting','deleted') NOT NULL,
  plugins        JSON         NOT NULL,
  note           TEXT         NOT NULL,
  reject_reason  TEXT         NULL,
  netbox_version VARCHAR(64)  NULL,
  last_error     TEXT         NULL,
  approved_by    VARCHAR(64)  NULL,
  created_at     DATETIME(6)  NOT NULL,
  updated_at     DATETIME(6)  NOT NULL,
  deleted_at     DATETIME(6)  NULL,
  -- 削除済みでない行だけが値を持つ。NULL はユニーク索引で重複を許されるので、
  -- 「削除済みでない netbox_id が一意」を DB 側で保証できる
  active_netbox_id VARCHAR(30) CHARACTER SET ascii COLLATE ascii_bin
    GENERATED ALWAYS AS (IF(status = 'deleted', NULL, netbox_id)) STORED,
  PRIMARY KEY (id),
  UNIQUE KEY uq_instances_active_netbox_id (active_netbox_id),
  KEY idx_instances_owner_status (owner_id, status),
  KEY idx_instances_status_created (status, created_at),
  KEY idx_instances_netbox_id (netbox_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS jobs (
  id           CHAR(26)     CHARACTER SET ascii NOT NULL,
  instance_id  CHAR(26)     CHARACTER SET ascii NOT NULL,
  type         ENUM('provision','reconfigure','destroy') NOT NULL,
  status       ENUM('queued','running','succeeded','failed') NOT NULL,
  attempts     INT          NOT NULL DEFAULT 0,
  worker_id    VARCHAR(128) NULL,
  locked_until DATETIME(6)  NULL,
  error        TEXT         NULL,
  created_at   DATETIME(6)  NOT NULL,
  updated_at   DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_jobs_claim (status, locked_until, created_at),
  KEY idx_jobs_instance (instance_id, created_at),
  CONSTRAINT fk_jobs_instance FOREIGN KEY (instance_id) REFERENCES instances (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS instance_events (
  id          CHAR(26)     CHARACTER SET ascii NOT NULL,
  instance_id CHAR(26)     CHARACTER SET ascii NOT NULL,
  actor_id    VARCHAR(128) NULL,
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
