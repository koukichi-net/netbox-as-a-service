ALTER TABLE messages
  ADD COLUMN failed_at DATETIME(6) NULL AFTER sent_at,
  ADD KEY idx_messages_sent (status, sent_at),
  ADD KEY idx_messages_failed (status, failed_at);
UPDATE messages SET failed_at = created_at WHERE status = 'failed' AND failed_at IS NULL;
