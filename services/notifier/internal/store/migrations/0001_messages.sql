CREATE TABLE IF NOT EXISTS messages (
  id CHAR(26) NOT NULL,
  idempotency_key VARCHAR(200) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  template VARCHAR(64) NOT NULL,
  to_addr VARCHAR(254) NOT NULL,
  subject VARCHAR(1000) NOT NULL,
  data JSON NULL,
  status ENUM('queued','sent','failed') NOT NULL DEFAULT 'queued',
  attempts INT UNSIGNED NOT NULL DEFAULT 0,
  last_error TEXT NULL,
  next_attempt_at DATETIME(6) NULL,
  created_at DATETIME(6) NOT NULL,
  sent_at DATETIME(6) NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_messages_idempotency_key (idempotency_key),
  KEY idx_messages_due (status, next_attempt_at),
  KEY idx_messages_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
