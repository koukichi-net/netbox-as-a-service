package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Session は auth のドメインに置くログインセッションの行。
type Session struct {
	ID         string
	TokenHash  [32]byte
	UserID     string
	AMR        string // pwd か hwk
	AuthTime   time.Time
	VerifiedAt time.Time // 直近の本人確認（パスワードかパスキー）の時刻
	IP         string
	UserAgent  string
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

// CreateSession はセッションを保存する。
func (s *Store) CreateSession(ctx context.Context, se Session) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO auth_sessions
		(id, token_hash, user_id, amr, auth_time, verified_at, ip, user_agent, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		se.ID, se.TokenHash[:], se.UserID, se.AMR, se.AuthTime.UTC(), se.VerifiedAt.UTC(), se.IP, se.UserAgent,
		se.CreatedAt.UTC(), se.ExpiresAt.UTC())
	return err
}

// GetSession は期限内のセッションと、その持ち主（確認済みで無効化されていないもの）を返す。
func (s *Store) GetSession(ctx context.Context, hash [32]byte, now time.Time) (Session, User, error) {
	var se Session
	var u User
	var verified, disabled sql.NullTime
	// password_hash は読まない（セッションの持ち主を使う処理では要らない）
	err := s.db.QueryRowContext(ctx, `SELECT s.id, s.amr, s.auth_time, s.verified_at, s.ip, s.user_agent, s.created_at, s.expires_at,
		u.id, u.email, u.display_name, u.email_verified_at, u.disabled_at, u.created_at, u.updated_at
		FROM auth_sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ? AND u.disabled_at IS NULL AND u.email_verified_at IS NOT NULL`,
		hash[:], now.UTC()).Scan(&se.ID, &se.AMR, &se.AuthTime, &se.VerifiedAt, &se.IP, &se.UserAgent, &se.CreatedAt, &se.ExpiresAt,
		&u.ID, &u.Email, &u.DisplayName, &verified, &disabled, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return se, u, ErrNotFound
	}
	if err != nil {
		return se, u, err
	}
	se.TokenHash = hash
	se.UserID = u.ID
	u.EmailVerifiedAt = timePtr(verified)
	u.DisabledAt = timePtr(disabled)
	return se, u, nil
}

// SessionExists は期限内のセッションが残っているかを返す。
func (s *Store) SessionExists(ctx context.Context, id string, now time.Time) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM auth_sessions WHERE id = ? AND expires_at > ?", id, now.UTC()).Scan(&n)
	return n > 0, err
}

// MarkVerified はセッションの本人確認の時刻を更新する。
func (s *Store) MarkVerified(ctx context.Context, id string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, "UPDATE auth_sessions SET verified_at = ? WHERE id = ?", now.UTC(), id)
	return err
}

// DeleteSession はセッションと、そこから発行したアクセストークンを消す。存在しなくてもエラーにしない。
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM auth_sessions WHERE id = ?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM oidc_access_tokens WHERE session_id = ?", id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM webauthn_ceremonies WHERE session_id = ?", id)
		return err
	})
}
