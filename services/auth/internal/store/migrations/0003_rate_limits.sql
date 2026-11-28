-- 公開側の未認証の経路の回数の上限（固定窓）。複数台で動かしても効くよう DB で数える。
-- bucket は「用途:接続元 IP」や「用途:メールアドレス」の SHA-256（メールアドレスをそのまま残さない）
CREATE TABLE IF NOT EXISTS rate_limits (
    bucket       BINARY(32)   NOT NULL,
    window_start DATETIME(6)  NOT NULL,
    hits         INT UNSIGNED NOT NULL,
    PRIMARY KEY (bucket, window_start),
    KEY ix_rate_limits_window_start (window_start)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
