package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Passkey はパスキーの行。Record は webauthn.Credential の JSON。
type Passkey struct {
	ID             string
	UserID         string
	CredentialID   []byte
	PublicKey      []byte
	SignCount      uint32
	Transports     string
	AAGUID         []byte
	Name           string
	BackupEligible bool
	BackupState    bool
	Record         []byte
	CreatedAt      time.Time
	LastUsedAt     *time.Time
}

const passkeyColumns = "id, user_id, credential_id, public_key, sign_count, transports, aaguid, name, backup_eligible, backup_state, record, created_at, last_used_at"

func scanPasskey(sc scanner) (Passkey, error) {
	var p Passkey
	var last sql.NullTime
	err := sc.Scan(&p.ID, &p.UserID, &p.CredentialID, &p.PublicKey, &p.SignCount, &p.Transports, &p.AAGUID, &p.Name,
		&p.BackupEligible, &p.BackupState, &p.Record, &p.CreatedAt, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	p.LastUsedAt = timePtr(last)
	return p, err
}

// ListPasskeys はユーザーのパスキーを登録順に返す。
func (s *Store) ListPasskeys(ctx context.Context, userID string) ([]Passkey, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+passkeyColumns+" FROM passkeys WHERE user_id = ? ORDER BY created_at, id", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Passkey{}
	for rows.Next() {
		p, err := scanPasskey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CountPasskeys はユーザーのパスキーの数を返す。
func (s *Store) CountPasskeys(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM passkeys WHERE user_id = ?", userID).Scan(&n)
	return n, err
}

// InsertPasskey はパスキーを保存する。ユーザーのパスキーが limit 個に達していれば ErrLimit、
// 同じ credential_id がすでにあれば ErrDuplicate を返す。
func (s *Store) InsertPasskey(ctx context.Context, p Passkey, limit int) error {
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		// ユーザーの行を押さえて、同時の追加で上限を超えないようにする
		var id string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM users WHERE id = ? FOR UPDATE", p.UserID).Scan(&id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM passkeys WHERE user_id = ?", p.UserID).Scan(&n); err != nil {
			return err
		}
		if n >= limit {
			return ErrLimit
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO passkeys ("+passkeyColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			p.ID, p.UserID, p.CredentialID, p.PublicKey, p.SignCount, p.Transports, p.AAGUID, p.Name,
			p.BackupEligible, p.BackupState, p.Record, p.CreatedAt.UTC(), nullTime(p.LastUsedAt))
		if isDuplicate(err) {
			return ErrDuplicate
		}
		return err
	})
}

// GetPasskeyByCredentialID は credential_id でパスキーを探す。
func (s *Store) GetPasskeyByCredentialID(ctx context.Context, credID []byte) (Passkey, error) {
	return scanPasskey(s.db.QueryRowContext(ctx, "SELECT "+passkeyColumns+" FROM passkeys WHERE credential_id = ?", credID))
}

// UpdatePasskeyUse はログインに使ったあとの sign_count、backup の状態、記録を書き戻す。
func (s *Store) UpdatePasskeyUse(ctx context.Context, id string, signCount uint32, backupState bool, record []byte, now time.Time) error {
	_, err := s.db.ExecContext(ctx, "UPDATE passkeys SET sign_count = ?, backup_state = ?, record = ?, last_used_at = ? WHERE id = ?",
		signCount, backupState, record, now.UTC(), id)
	return err
}

// RenamePasskey はユーザーのパスキーの名前を変える。
func (s *Store) RenamePasskey(ctx context.Context, userID, id, name string) error {
	res, err := s.db.ExecContext(ctx, "UPDATE passkeys SET name = ? WHERE id = ? AND user_id = ?", name, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// 同じ名前のままのときも 0 になるので、存在を確かめる
		var c int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM passkeys WHERE id = ? AND user_id = ?", id, userID).Scan(&c); err != nil {
			return err
		}
		if c == 0 {
			return ErrNotFound
		}
	}
	return nil
}

// DeletePasskey はユーザーのパスキーを消し、消した行を返す。
func (s *Store) DeletePasskey(ctx context.Context, userID, id string) (Passkey, error) {
	var p Passkey
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		p, err = scanPasskey(tx.QueryRowContext(ctx, "SELECT "+passkeyColumns+" FROM passkeys WHERE id = ? AND user_id = ? FOR UPDATE", id, userID))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM passkeys WHERE id = ?", id)
		return err
	})
	return p, err
}

// Ceremony は WebAuthn の登録・認証の途中の状態。
type Ceremony struct {
	Kind      string // register / login / reauth
	UserID    string
	SessionID string
	Data      []byte
	ExpiresAt time.Time
}

// SaveCeremony は手続きの状態を保存する。
func (s *Store) SaveCeremony(ctx context.Context, idHash [32]byte, c Ceremony) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO webauthn_ceremonies (id_hash, kind, user_id, session_id, data, expires_at) VALUES (?, ?, ?, ?, ?, ?)",
		idHash[:], c.Kind, nullString(c.UserID), nullString(c.SessionID), c.Data, c.ExpiresAt.UTC())
	return err
}

// ConsumeCeremony は期限内の手続きを取り出して消す。種類が違うもの、期限切れのものは ErrNotFound。
func (s *Store) ConsumeCeremony(ctx context.Context, idHash [32]byte, kind string, now time.Time) (Ceremony, error) {
	var c Ceremony
	rejected := false
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var uid, sid sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT kind, user_id, session_id, data, expires_at FROM webauthn_ceremonies WHERE id_hash = ? FOR UPDATE",
			idHash[:]).Scan(&c.Kind, &uid, &sid, &c.Data, &c.ExpiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM webauthn_ceremonies WHERE id_hash = ?", idHash[:]); err != nil {
			return err
		}
		c.UserID, c.SessionID = uid.String, sid.String
		// 種類違い・期限切れでも消したことは確定させ、呼び出し側には見つからなかったと返す
		rejected = c.Kind != kind || !c.ExpiresAt.After(now)
		return nil
	})
	if err == nil && rejected {
		return Ceremony{}, ErrNotFound
	}
	return c, err
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
