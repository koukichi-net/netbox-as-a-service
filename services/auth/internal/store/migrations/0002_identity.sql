-- ID 基盤への改訂（設計書 12 章）。role をグループに移し、OIDC とパスキーの表を足す。
-- 途中で落ちても起動し直せば最後まで進むよう、どの文も冪等にする（CREATE / DROP は IF [NOT] EXISTS、
-- INSERT は IGNORE、ALTER は直前の「-- @if」の条件で information_schema を見てから行う）。

-- groups は MySQL 8 の予約語なので、常にバッククォートで囲む
CREATE TABLE IF NOT EXISTS `groups` (
    id         CHAR(26)    CHARACTER SET ascii NOT NULL,
    name       VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    created_at DATETIME(6) NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_groups_name (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS user_groups (
    user_id    CHAR(26)    CHARACTER SET ascii NOT NULL,
    group_id   CHAR(26)    CHARACTER SET ascii NOT NULL,
    created_at DATETIME(6) NOT NULL,
    PRIMARY KEY (user_id, group_id),
    KEY ix_user_groups_group (group_id),
    CONSTRAINT fk_user_groups_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    CONSTRAINT fk_user_groups_group FOREIGN KEY (group_id) REFERENCES `groups` (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- 既存の admin は naas-admin グループへ移す（role の列を消す前に）
INSERT IGNORE INTO `groups` (id, name, created_at) VALUES ('01JNAASADM1N00000000000000', 'naas-admin', UTC_TIMESTAMP(6));
-- @if column_exists users role
INSERT IGNORE INTO user_groups (user_id, group_id, created_at)
    SELECT u.id, g.id, UTC_TIMESTAMP(6) FROM users u JOIN `groups` g ON g.name = 'naas-admin' WHERE u.role = 'admin';
-- @if index_exists users ix_users_role
ALTER TABLE users DROP INDEX ix_users_role;
-- @if column_exists users role
ALTER TABLE users DROP COLUMN role;

-- portal 向けのセッション API は廃止する
DROP TABLE IF EXISTS sessions;

-- auth のドメインにだけ置くログインセッション（SSO の元）
CREATE TABLE IF NOT EXISTS auth_sessions (
    id          CHAR(26)     CHARACTER SET ascii NOT NULL,
    token_hash  BINARY(32)   NOT NULL,
    user_id     CHAR(26)     CHARACTER SET ascii NOT NULL,
    amr         VARCHAR(32)  CHARACTER SET ascii NOT NULL,
    auth_time   DATETIME(6)  NOT NULL,
    verified_at DATETIME(6)  NOT NULL,
    ip          VARCHAR(45)  NOT NULL DEFAULT '',
    user_agent  VARCHAR(512) NOT NULL DEFAULT '',
    created_at  DATETIME(6)  NOT NULL,
    expires_at  DATETIME(6)  NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_auth_sessions_token (token_hash),
    KEY ix_auth_sessions_user (user_id),
    KEY ix_auth_sessions_expires_at (expires_at),
    CONSTRAINT fk_auth_sessions_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- record は webauthn.Credential の JSON。列に出した値と同じものを、ライブラリへ正確に戻すために持つ
CREATE TABLE IF NOT EXISTS passkeys (
    id              CHAR(26)        CHARACTER SET ascii NOT NULL,
    user_id         CHAR(26)        CHARACTER SET ascii NOT NULL,
    credential_id   VARBINARY(1023) NOT NULL,
    public_key      BLOB            NOT NULL,
    sign_count      INT UNSIGNED    NOT NULL DEFAULT 0,
    transports      VARCHAR(255)    CHARACTER SET ascii NOT NULL DEFAULT '',
    aaguid          BINARY(16)      NOT NULL,
    name            VARCHAR(64)     NOT NULL,
    backup_eligible TINYINT(1)      NOT NULL DEFAULT 0,
    backup_state    TINYINT(1)      NOT NULL DEFAULT 0,
    record          JSON            NOT NULL,
    created_at      DATETIME(6)     NOT NULL,
    last_used_at    DATETIME(6)     NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_passkeys_credential (credential_id),
    KEY ix_passkeys_user (user_id, created_at),
    CONSTRAINT fk_passkeys_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- WebAuthn の登録・認証の途中の状態（challenge など）。一度使ったら消す
CREATE TABLE IF NOT EXISTS webauthn_ceremonies (
    id_hash    BINARY(32)  NOT NULL,
    kind       ENUM('register','login','reauth') NOT NULL,
    user_id    CHAR(26)    CHARACTER SET ascii NULL,
    session_id CHAR(26)    CHARACTER SET ascii NULL,
    data       JSON        NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    PRIMARY KEY (id_hash),
    KEY ix_webauthn_ceremonies_expires_at (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS oidc_auth_requests (
    id                    CHAR(26)      CHARACTER SET ascii NOT NULL,
    client_id             VARCHAR(128)  CHARACTER SET ascii NOT NULL,
    redirect_uri          VARCHAR(2000) NOT NULL,
    scopes                VARCHAR(1000) NOT NULL,
    state                 VARCHAR(2000) NOT NULL DEFAULT '',
    nonce                 VARCHAR(2000) NOT NULL DEFAULT '',
    response_type         VARCHAR(64)   CHARACTER SET ascii NOT NULL,
    response_mode         VARCHAR(32)   CHARACTER SET ascii NOT NULL DEFAULT '',
    code_challenge        VARCHAR(128)  CHARACTER SET ascii NOT NULL,
    code_challenge_method VARCHAR(16)   CHARACTER SET ascii NOT NULL,
    prompt                VARCHAR(128)  CHARACTER SET ascii NOT NULL DEFAULT '',
    max_age               INT UNSIGNED  NULL,
    login_hint            VARCHAR(254)  NOT NULL DEFAULT '',
    user_id               CHAR(26)      CHARACTER SET ascii NULL,
    session_id            CHAR(26)      CHARACTER SET ascii NULL,
    auth_time             DATETIME(6)   NULL,
    amr                   VARCHAR(32)   CHARACTER SET ascii NOT NULL DEFAULT '',
    done                  TINYINT(1)    NOT NULL DEFAULT 0,
    code_hash             BINARY(32)    NULL,
    code_expires_at       DATETIME(6)   NULL,
    created_at            DATETIME(6)   NOT NULL,
    expires_at            DATETIME(6)   NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_oidc_auth_requests_code (code_hash),
    KEY ix_oidc_auth_requests_expires_at (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- アクセストークン。値そのものは暗号化した「id:sub」で、DB には id だけを持つ。行を消すと失効する
CREATE TABLE IF NOT EXISTS oidc_access_tokens (
    id         CHAR(26)      CHARACTER SET ascii NOT NULL,
    client_id  VARCHAR(128)  CHARACTER SET ascii NOT NULL,
    user_id    CHAR(26)      CHARACTER SET ascii NOT NULL,
    session_id CHAR(26)      CHARACTER SET ascii NULL,
    scopes     VARCHAR(1000) NOT NULL,
    created_at DATETIME(6)   NOT NULL,
    expires_at DATETIME(6)   NOT NULL,
    PRIMARY KEY (id),
    KEY ix_oidc_access_tokens_user (user_id),
    KEY ix_oidc_access_tokens_session (session_id),
    KEY ix_oidc_access_tokens_expires_at (expires_at),
    CONSTRAINT fk_oidc_access_tokens_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- ID トークンの署名鍵。入れ替えに備えて複数持てる（retired_at が NULL のものを公開し、最も新しいもので署名する）
CREATE TABLE IF NOT EXISTS oidc_signing_keys (
    id          CHAR(26)    CHARACTER SET ascii NOT NULL,
    algorithm   VARCHAR(16) CHARACTER SET ascii NOT NULL,
    private_key BLOB        NOT NULL,
    created_at  DATETIME(6) NOT NULL,
    retired_at  DATETIME(6) NULL,
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- 起動時に作る乱数の秘密（アクセストークンと認可コードの暗号鍵など）
CREATE TABLE IF NOT EXISTS secrets (
    name       VARCHAR(64)    CHARACTER SET ascii NOT NULL,
    value      VARBINARY(256) NOT NULL,
    created_at DATETIME(6)    NOT NULL,
    PRIMARY KEY (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
