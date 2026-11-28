package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/crypt"
)

// AuthRequest は OIDC の認可リクエストの行。
type AuthRequest struct {
	ID                  string
	ClientID            string
	RedirectURI         string
	Scopes              string // 空白区切り
	State               string
	Nonce               string
	ResponseType        string
	ResponseMode        string
	CodeChallenge       string
	CodeChallengeMethod string
	Prompt              string // 空白区切り
	MaxAge              *uint
	LoginHint           string
	UserID              string
	SessionID           string
	AuthTime            *time.Time
	AMR                 string
	Done                bool
	CreatedAt           time.Time
	ExpiresAt           time.Time
}

// HasPrompt は prompt（空白区切り）に p が含まれるかを返す。
func (a AuthRequest) HasPrompt(p string) bool {
	for _, v := range strings.Fields(a.Prompt) {
		if v == p {
			return true
		}
	}
	return false
}

const authRequestColumns = `id, client_id, redirect_uri, scopes, state, nonce, response_type, response_mode,
	code_challenge, code_challenge_method, prompt, max_age, login_hint, user_id, session_id, auth_time, amr, done, created_at, expires_at`

func scanAuthRequest(sc scanner) (AuthRequest, error) {
	var a AuthRequest
	var maxAge sql.NullInt64
	var uid, sid sql.NullString
	var authTime sql.NullTime
	err := sc.Scan(&a.ID, &a.ClientID, &a.RedirectURI, &a.Scopes, &a.State, &a.Nonce, &a.ResponseType, &a.ResponseMode,
		&a.CodeChallenge, &a.CodeChallengeMethod, &a.Prompt, &maxAge, &a.LoginHint, &uid, &sid, &authTime, &a.AMR, &a.Done,
		&a.CreatedAt, &a.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	if maxAge.Valid {
		v := uint(maxAge.Int64)
		a.MaxAge = &v
	}
	a.UserID, a.SessionID = uid.String, sid.String
	a.AuthTime = timePtr(authTime)
	return a, nil
}

// CreateAuthRequest は認可リクエストを保存する。
func (s *Store) CreateAuthRequest(ctx context.Context, a AuthRequest) error {
	var maxAge any
	if a.MaxAge != nil {
		maxAge = *a.MaxAge
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO oidc_auth_requests (`+authRequestColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, '', 0, ?, ?)`,
		a.ID, a.ClientID, a.RedirectURI, a.Scopes, a.State, a.Nonce, a.ResponseType, a.ResponseMode,
		a.CodeChallenge, a.CodeChallengeMethod, a.Prompt, maxAge, a.LoginHint, a.CreatedAt.UTC(), a.ExpiresAt.UTC())
	return err
}

// GetAuthRequest は期限内の認可リクエストを返す。
func (s *Store) GetAuthRequest(ctx context.Context, id string, now time.Time) (AuthRequest, error) {
	return scanAuthRequest(s.db.QueryRowContext(ctx, "SELECT "+authRequestColumns+" FROM oidc_auth_requests WHERE id = ? AND expires_at > ?", id, now.UTC()))
}

// CompleteAuthRequest は認可リクエストにログインした利用者を結び付け、完了にする。
func (s *Store) CompleteAuthRequest(ctx context.Context, id, userID, sessionID, amr string, authTime, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE oidc_auth_requests SET user_id = ?, session_id = ?, amr = ?, auth_time = ?, done = 1
		WHERE id = ? AND expires_at > ? AND code_hash IS NULL`, userID, sessionID, amr, authTime.UTC(), id, now.UTC())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SaveAuthCode は認可コード（の SHA-256）を認可リクエストに結び付ける。
func (s *Store) SaveAuthCode(ctx context.Context, id string, codeHash [32]byte, expires time.Time) error {
	res, err := s.db.ExecContext(ctx, "UPDATE oidc_auth_requests SET code_hash = ?, code_expires_at = ? WHERE id = ? AND done = 1 AND code_hash IS NULL",
		codeHash[:], expires.UTC(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ConsumeAuthCode は認可コードで認可リクエストを取り出し、同じコードを二度と使えないようにする。
func (s *Store) ConsumeAuthCode(ctx context.Context, codeHash [32]byte, now time.Time) (AuthRequest, error) {
	var a AuthRequest
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		a, err = scanAuthRequest(tx.QueryRowContext(ctx, "SELECT "+authRequestColumns+` FROM oidc_auth_requests
			WHERE code_hash = ? AND done = 1 AND code_expires_at > ? FOR UPDATE`, codeHash[:], now.UTC()))
		if err != nil {
			return err
		}
		// コードを外しておく（トークンを発行したら行ごと消える）
		_, err = tx.ExecContext(ctx, "UPDATE oidc_auth_requests SET code_hash = NULL, code_expires_at = NULL, expires_at = LEAST(expires_at, ?) WHERE id = ?",
			now.Add(time.Minute).UTC(), a.ID)
		return err
	})
	return a, err
}

// DeleteAuthRequest は認可リクエストを消す。
func (s *Store) DeleteAuthRequest(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM oidc_auth_requests WHERE id = ?", id)
	return err
}

// AccessToken はアクセストークンの行。
type AccessToken struct {
	ID        string
	ClientID  string
	UserID    string
	SessionID string
	Scopes    string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// InsertAccessToken はアクセストークンを保存する。発行元のセッションがすでに消えていれば ErrNotFound。
func (s *Store) InsertAccessToken(ctx context.Context, t AccessToken) error {
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		if t.SessionID != "" {
			var n int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM auth_sessions WHERE id = ? AND user_id = ? FOR SHARE", t.SessionID, t.UserID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return ErrNotFound
			}
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO oidc_access_tokens (id, client_id, user_id, session_id, scopes, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
			t.ID, t.ClientID, t.UserID, nullString(t.SessionID), t.Scopes, t.CreatedAt.UTC(), t.ExpiresAt.UTC())
		return err
	})
}

// GetActiveAccessToken は期限内で、持ち主が確認済み・有効なアクセストークンと持ち主を返す（password_hash は読まない）。
func (s *Store) GetActiveAccessToken(ctx context.Context, id, subject string, now time.Time) (AccessToken, User, error) {
	var t AccessToken
	var u User
	var sid sql.NullString
	var verified, disabled sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT t.id, t.client_id, t.user_id, t.session_id, t.scopes, t.created_at, t.expires_at,
		u.id, u.email, u.display_name, u.email_verified_at, u.disabled_at, u.created_at, u.updated_at
		FROM oidc_access_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.id = ? AND t.user_id = ? AND t.expires_at > ? AND u.disabled_at IS NULL AND u.email_verified_at IS NOT NULL`,
		id, subject, now.UTC()).Scan(&t.ID, &t.ClientID, &t.UserID, &sid, &t.Scopes, &t.CreatedAt, &t.ExpiresAt,
		&u.ID, &u.Email, &u.DisplayName, &verified, &disabled, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return t, u, ErrNotFound
	}
	if err != nil {
		return t, u, err
	}
	t.SessionID = sid.String
	u.EmailVerifiedAt = timePtr(verified)
	u.DisabledAt = timePtr(disabled)
	return t, u, nil
}

// DeleteAccessToken はクライアントのアクセストークンを消す。なければ何もしない。
func (s *Store) DeleteAccessToken(ctx context.Context, id, clientID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM oidc_access_tokens WHERE id = ? AND client_id = ?", id, clientID)
	return err
}

// SigningKey は署名鍵の行。PrivateKey は PKCS#8 の DER（DB には MASTER_KEY から導いた鍵で暗号化して置く）。
type SigningKey struct {
	ID         string
	Algorithm  string
	PrivateKey []byte
	CreatedAt  time.Time
}

func signingKeyAAD(id string) []byte { return []byte("oidc_signing_keys:" + id) }
func secretAAD(name string) []byte   { return []byte("secrets:" + name) }

// ActiveSigningKeys は公開中の署名鍵を新しい順に、復号して返す。
func (s *Store) ActiveSigningKeys(ctx context.Context, aead *crypt.AEAD) ([]SigningKey, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, algorithm, private_key, created_at FROM oidc_signing_keys WHERE retired_at IS NULL ORDER BY created_at DESC, id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SigningKey
	for rows.Next() {
		var k SigningKey
		var enc []byte
		if err := rows.Scan(&k.ID, &k.Algorithm, &enc, &k.CreatedAt); err != nil {
			return nil, err
		}
		if k.PrivateKey, err = aead.Open(enc, signingKeyAAD(k.ID)); err != nil {
			return nil, fmt.Errorf("署名鍵 %s: %w", k.ID, err)
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// InsertSigningKey は署名鍵を暗号化して保存する。
func (s *Store) InsertSigningKey(ctx context.Context, k SigningKey, aead *crypt.AEAD) error {
	enc, err := aead.Seal(k.PrivateKey, signingKeyAAD(k.ID))
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO oidc_signing_keys (id, algorithm, private_key, created_at) VALUES (?, ?, ?, ?)",
		k.ID, k.Algorithm, enc, k.CreatedAt.UTC())
	return err
}

// EnsureSecret は名前の秘密を復号して返す。なければ n バイトの乱数で作り、暗号化して保存する
// （同時に起動しても同じ値になる）。
func (s *Store) EnsureSecret(ctx context.Context, name string, n int, now time.Time, aead *crypt.AEAD) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	enc, err := aead.Seal(b, secretAAD(name))
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, "INSERT IGNORE INTO secrets (name, value, created_at) VALUES (?, ?, ?)", name, enc, now.UTC()); err != nil {
		return nil, err
	}
	var v []byte
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM secrets WHERE name = ?", name).Scan(&v); err != nil {
		return nil, err
	}
	plain, err := aead.Open(v, secretAAD(name))
	if err != nil {
		return nil, fmt.Errorf("秘密 %s: %w", name, err)
	}
	return plain, nil
}

// EncryptLegacySecrets は、暗号化の前に平文で保存された秘密と署名鍵を暗号化し直し、直した行の数を返す。
// 起動のたびに呼んでよい（暗号化済みの行は触らない）。値を比べて書き換えるので、同時に起動しても二重に暗号化しない。
func (s *Store) EncryptLegacySecrets(ctx context.Context, aead *crypt.AEAD) (int, error) {
	n := 0
	for _, t := range []struct {
		table, key, value string
		aad               func(string) []byte
	}{
		{"secrets", "name", "value", secretAAD},
		{"oidc_signing_keys", "id", "private_key", signingKeyAAD},
	} {
		rows, err := s.db.QueryContext(ctx, "SELECT "+t.key+", "+t.value+" FROM "+t.table)
		if err != nil {
			return n, err
		}
		type row struct {
			key   string
			value []byte
		}
		var plain []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.key, &r.value); err != nil {
				rows.Close()
				return n, err
			}
			if !crypt.IsSealed(r.value) {
				plain = append(plain, r)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return n, err
		}
		for _, r := range plain {
			enc, err := aead.Seal(r.value, t.aad(r.key))
			if err != nil {
				return n, err
			}
			res, err := s.db.ExecContext(ctx, "UPDATE "+t.table+" SET "+t.value+" = ? WHERE "+t.key+" = ? AND "+t.value+" = ?",
				enc, r.key, r.value)
			if err != nil {
				return n, err
			}
			if c, _ := res.RowsAffected(); c > 0 {
				n++
			}
		}
	}
	return n, nil
}

// WithLock は MySQL の名前付きロックを取って fn を実行する（複数のプロセスが同時に初期化しないように）。
func (s *Store) WithLock(ctx context.Context, name string, fn func() error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 30)", name).Scan(&got); err != nil {
		return err
	}
	if !got.Valid || got.Int64 != 1 {
		return errors.New("ロックを 30 秒以内に取れませんでした: " + name)
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "SELECT RELEASE_LOCK(?)", name) //nolint:errcheck
	return fn()
}
