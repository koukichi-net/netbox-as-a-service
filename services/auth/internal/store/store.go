// Package store は MySQL への読み書きを行う。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

var (
	ErrNotFound     = errors.New("store: 見つかりません")
	ErrEmailTaken   = errors.New("store: メールアドレスは使用済みです")
	ErrTokenInvalid = errors.New("store: トークンが無効です")
	ErrLimit        = errors.New("store: 上限に達しています")
	ErrDuplicate    = errors.New("store: すでに登録されています")
	ErrLastAdmin    = errors.New("store: 管理者のグループの有効な最後の 1 人です")
)

// Purpose はメールトークンの用途。
type Purpose string

const (
	PurposeVerify Purpose = "verify"
	PurposeReset  Purpose = "reset"
)

// User はユーザーの行。Groups と PasskeyCount は LoadDetails で埋める。
type User struct {
	ID              string
	Email           string
	DisplayName     string
	PasswordHash    string
	EmailVerifiedAt *time.Time
	DisabledAt      *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time

	Groups       []string
	PasskeyCount int
}

// Active はログインしてよい状態（確認済みで無効化されていない）かを返す。
func (u User) Active() bool { return u.EmailVerifiedAt != nil && u.DisabledAt == nil }

// InGroup はグループに属しているかを返す。Groups が読み込まれている必要がある。
func (u User) InGroup(name string) bool {
	for _, g := range u.Groups {
		if g == name {
			return true
		}
	}
	return false
}

// EmailToken はメール確認・パスワード再設定のトークンの行。
type EmailToken struct {
	TokenHash [32]byte
	UserID    string
	Purpose   Purpose
	ExpiresAt time.Time
}

// Open は DSN を整えて DB に接続する。時刻を UTC で扱い、文字コードを utf8mb4 にそろえる。
func Open(dsn string) (*sql.DB, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("DB_DSN を解釈できません: %w", err)
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params["time_zone"] = "'+00:00'"
	cfg.Collation = "utf8mb4_0900_ai_ci"
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	// 問い合わせごとに client span（「操作 表」、db.namespace は DB 名）を作り、遅い問い合わせとエラーは親の span の
	// イベントにもする（記録中の span の下だけ。docs/otel-design.md 3.2。OpenTelemetry が無効なら connector のまま）
	db := sql.OpenDB(telemetry.WrapConnectorNamespace(connector, cfg.DBName))
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(30 * time.Minute)
	return db, nil
}

// Store は DB の操作をまとめたもの。
type Store struct {
	db *sql.DB
}

// New は Store を作る。
func New(db *sql.DB) *Store { return &Store{db: db} }

// DB は内部の *sql.DB を返す（テスト用）。
func (s *Store) DB() *sql.DB { return s.db }

// Ping は DB に接続できるかを確かめる。
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func isDuplicate(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

const userColumns = "id, email, display_name, password_hash, email_verified_at, disabled_at, created_at, updated_at"

type scanner interface{ Scan(...any) error }

func scanUser(sc scanner) (User, error) {
	var u User
	var verified, disabled sql.NullTime
	if err := sc.Scan(&u.ID, &u.Email, &u.DisplayName, &u.PasswordHash, &verified, &disabled, &u.CreatedAt, &u.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return u, ErrNotFound
		}
		return u, err
	}
	u.EmailVerifiedAt = timePtr(verified)
	u.DisabledAt = timePtr(disabled)
	return u, nil
}

func timePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

func withTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// CreateUser はユーザーを作り、tok があれば同じトランザクションでメールトークンも作る。
func (s *Store) CreateUser(ctx context.Context, u User, tok *EmailToken) error {
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO users (`+userColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			u.ID, u.Email, u.DisplayName, u.PasswordHash, nullTime(u.EmailVerifiedAt), nullTime(u.DisabledAt),
			u.CreatedAt.UTC(), u.UpdatedAt.UTC())
		if err != nil {
			if isDuplicate(err) {
				return ErrEmailTaken
			}
			return err
		}
		if tok != nil {
			return insertEmailToken(ctx, tx, *tok)
		}
		return nil
	})
}

// GetUserByID は ID でユーザーを探す。
func (s *Store) GetUserByID(ctx context.Context, id string) (User, error) {
	return scanUser(s.db.QueryRowContext(ctx, "SELECT "+userColumns+" FROM users WHERE id = ?", id))
}

// GetUserByEmail はメールアドレス（正規化済み）でユーザーを探す。
func (s *Store) GetUserByEmail(ctx context.Context, email string) (User, error) {
	return scanUser(s.db.QueryRowContext(ctx, "SELECT "+userColumns+" FROM users WHERE email = ?", email))
}

// GetUserDetail は ID でユーザーを探し、グループとパスキーの数も読む。
func (s *Store) GetUserDetail(ctx context.Context, id string) (User, error) {
	u, err := s.GetUserByID(ctx, id)
	if err != nil {
		return u, err
	}
	us := []User{u}
	if err := s.LoadDetails(ctx, us); err != nil {
		return u, err
	}
	return us[0], nil
}

// LoadDetails はユーザーのグループとパスキーの数をまとめて読む。
func (s *Store) LoadDetails(ctx context.Context, users []User) error {
	if len(users) == 0 {
		return nil
	}
	idx := map[string]int{}
	ph := make([]string, 0, len(users))
	args := make([]any, 0, len(users))
	for i := range users {
		users[i].Groups = []string{}
		users[i].PasskeyCount = 0
		idx[users[i].ID] = i
		ph = append(ph, "?")
		args = append(args, users[i].ID)
	}
	in := strings.Join(ph, ",")
	rows, err := s.db.QueryContext(ctx, "SELECT ug.user_id, g.name FROM user_groups ug JOIN `groups` g ON g.id = ug.group_id WHERE ug.user_id IN ("+in+") ORDER BY g.name", args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var uid, name string
		if err := rows.Scan(&uid, &name); err != nil {
			rows.Close()
			return err
		}
		users[idx[uid]].Groups = append(users[idx[uid]].Groups, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = s.db.QueryContext(ctx, "SELECT user_id, COUNT(*) FROM passkeys WHERE user_id IN ("+in+") GROUP BY user_id", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var uid string
		var n int
		if err := rows.Scan(&uid, &n); err != nil {
			return err
		}
		users[idx[uid]].PasskeyCount = n
	}
	return rows.Err()
}

// ListFilter は一覧の絞り込み条件。
type ListFilter struct {
	Query  string
	Group  string
	Limit  int
	Offset int
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// ListUsers はユーザーの一覧と総数を返す。新しい順に並べ、グループとパスキーの数も読む。
func (s *Store) ListUsers(ctx context.Context, f ListFilter) ([]User, int, error) {
	var where []string
	var args []any
	if f.Query != "" {
		where = append(where, "(u.email LIKE ? OR u.display_name LIKE ?)")
		args = append(args, "%"+escapeLike(strings.ToLower(f.Query))+"%", "%"+escapeLike(f.Query)+"%")
	}
	if f.Group != "" {
		where = append(where, "EXISTS (SELECT 1 FROM user_groups ug JOIN `groups` g ON g.id = ug.group_id WHERE ug.user_id = u.id AND g.name = ?)")
		args = append(args, f.Group)
	}
	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users u"+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	cols := "u.id, u.email, u.display_name, u.password_hash, u.email_verified_at, u.disabled_at, u.created_at, u.updated_at"
	rows, err := s.db.QueryContext(ctx, "SELECT "+cols+" FROM users u"+cond+" ORDER BY u.created_at DESC, u.id DESC LIMIT ? OFFSET ?",
		append(args, f.Limit, f.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	users := []User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		users = append(users, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := s.LoadDetails(ctx, users); err != nil {
		return nil, 0, err
	}
	return users, total, nil
}

// revokeUser はユーザーのログインセッション、発行済みのトークン、途中の WebAuthn の手続きをすべて消す。
// keepSession が空でなければ、そのセッションとそこから発行したトークンだけは残す。
func revokeUser(ctx context.Context, ex execer, userID, keepSession string) error {
	if keepSession == "" {
		for _, q := range []string{
			"DELETE FROM auth_sessions WHERE user_id = ?",
			"DELETE FROM oidc_access_tokens WHERE user_id = ?",
			"DELETE FROM webauthn_ceremonies WHERE user_id = ?",
			"UPDATE oidc_auth_requests SET done = 0, code_hash = NULL WHERE user_id = ?",
		} {
			if _, err := ex.ExecContext(ctx, q, userID); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := ex.ExecContext(ctx, "DELETE FROM auth_sessions WHERE user_id = ? AND id <> ?", userID, keepSession); err != nil {
		return err
	}
	_, err := ex.ExecContext(ctx, "DELETE FROM oidc_access_tokens WHERE user_id = ? AND (session_id IS NULL OR session_id <> ?)", userID, keepSession)
	return err
}

// SetDisabled はユーザーの無効化を切り替える。無効にしたときは、セッションと発行済みのトークンをすべて失効させる。
// protectGroup（管理者のグループ）の有効な最後の 1 人を無効にしようとしたら ErrLastAdmin を返す。
func (s *Store) SetDisabled(ctx context.Context, id string, disabled bool, now time.Time, protectGroup string) (User, error) {
	var u User
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		// 管理者のグループの行を先に押さえ、管理者の人数にかかわる変更を直列にする（鍵の順はグループ → 利用者）
		gid, err := lockGroup(ctx, tx, protectGroup)
		if err != nil {
			return err
		}
		u, err = scanUser(tx.QueryRowContext(ctx, "SELECT "+userColumns+" FROM users WHERE id = ? FOR UPDATE", id))
		if err != nil {
			return err
		}
		switch {
		case disabled && u.DisabledAt == nil:
			if err := guardLastAdmin(ctx, tx, gid, id); err != nil {
				return err
			}
			t := now.UTC()
			u.DisabledAt = &t
		case !disabled && u.DisabledAt != nil:
			u.DisabledAt = nil
		default:
			// 変化なし。ただし無効のままなら念のため失効させる
			if disabled {
				return revokeUser(ctx, tx, id, "")
			}
			return nil
		}
		u.UpdatedAt = now.UTC()
		if _, err := tx.ExecContext(ctx, "UPDATE users SET disabled_at = ?, updated_at = ? WHERE id = ?",
			nullTime(u.DisabledAt), u.UpdatedAt, id); err != nil {
			return err
		}
		if disabled {
			return revokeUser(ctx, tx, id, "")
		}
		return nil
	})
	return u, err
}

// UpdateDisplayName は表示名を書き換える。
func (s *Store) UpdateDisplayName(ctx context.Context, id, name string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, "UPDATE users SET display_name = ?, updated_at = ? WHERE id = ?", name, now.UTC(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdatePasswordHash はパスワードのハッシュだけを書き換える（パラメータを変えたあとの作り直し用）。
func (s *Store) UpdatePasswordHash(ctx context.Context, id, hash string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, "UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?", hash, now.UTC(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ChangePassword はパスワードを変え、keepSession 以外のセッションと、そこから発行したトークンを失効させる。
func (s *Store) ChangePassword(ctx context.Context, id, hash, keepSession string, now time.Time) error {
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?", hash, now.UTC(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return revokeUser(ctx, tx, id, keepSession)
	})
}

func insertEmailToken(ctx context.Context, ex execer, t EmailToken) error {
	_, err := ex.ExecContext(ctx, "INSERT INTO email_tokens (token_hash, user_id, purpose, expires_at) VALUES (?, ?, ?, ?)",
		t.TokenHash[:], t.UserID, string(t.Purpose), t.ExpiresAt.UTC())
	return err
}

// InsertEmailToken はメールトークンを保存する。
func (s *Store) InsertEmailToken(ctx context.Context, t EmailToken) error {
	return insertEmailToken(ctx, s.db, t)
}

// HasUnusedTokenExpiringAfter は、未使用で期限が t より後のトークンがあるかを返す。
// email_tokens には発行時刻がないため、「期限 − 有効期間」を発行時刻とみなして連続発行の抑止に使う。
func (s *Store) HasUnusedTokenExpiringAfter(ctx context.Context, userID string, purpose Purpose, t time.Time) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM email_tokens
		WHERE user_id = ? AND purpose = ? AND used_at IS NULL AND expires_at > ?`, userID, string(purpose), t.UTC()).Scan(&n)
	return n > 0, err
}

// ResetTokenValid はパスワード再設定のトークンがまだ使えるかを返す（消費はしない）。
func (s *Store) ResetTokenValid(ctx context.Context, hash [32]byte, now time.Time) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM email_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.token_hash = ? AND t.purpose = ? AND t.used_at IS NULL AND t.expires_at > ? AND u.disabled_at IS NULL`,
		hash[:], string(PurposeReset), now.UTC()).Scan(&n)
	return n > 0, err
}

// consumeToken は未使用で期限内のトークンを使用済みにし、持ち主のユーザーを返す。
func consumeToken(ctx context.Context, tx *sql.Tx, hash [32]byte, purpose Purpose, now time.Time) (User, error) {
	var userID string
	err := tx.QueryRowContext(ctx, `SELECT user_id FROM email_tokens
		WHERE token_hash = ? AND purpose = ? AND used_at IS NULL AND expires_at > ? FOR UPDATE`,
		hash[:], string(purpose), now.UTC()).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrTokenInvalid
	}
	if err != nil {
		return User{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE email_tokens SET used_at = ? WHERE token_hash = ?", now.UTC(), hash[:]); err != nil {
		return User{}, err
	}
	u, err := scanUser(tx.QueryRowContext(ctx, "SELECT "+userColumns+" FROM users WHERE id = ? FOR UPDATE", userID))
	if errors.Is(err, ErrNotFound) {
		return User{}, ErrTokenInvalid
	}
	return u, err
}

// ConsumeVerifyToken はメール確認のトークンを使い、メールアドレスを確認済みにする。
func (s *Store) ConsumeVerifyToken(ctx context.Context, hash [32]byte, now time.Time) (User, error) {
	var u User
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		u, err = consumeToken(ctx, tx, hash, PurposeVerify, now)
		if err != nil {
			return err
		}
		if u.EmailVerifiedAt == nil {
			t := now.UTC()
			u.EmailVerifiedAt = &t
			u.UpdatedAt = t
			_, err = tx.ExecContext(ctx, "UPDATE users SET email_verified_at = ?, updated_at = ? WHERE id = ?", t, t, u.ID)
		}
		return err
	})
	return u, err
}

// ConsumeResetToken はパスワード再設定のトークンを使い、パスワードを書き換えて、
// ログインセッションと発行済みのトークンをすべて失効させる。
// 乗っ取った側が足したパスキーで入り直せないよう、パスキーもすべて消し、消したものの名前を返す。
// メールを受け取れたことの証明にもなるので、未確認ならメールアドレスを確認済みにする。
// 無効化されたユーザーのトークンは無効として扱う。
func (s *Store) ConsumeResetToken(ctx context.Context, hash [32]byte, newHash string, now time.Time) (User, []string, error) {
	var u User
	var removed []string
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		u, err = consumeToken(ctx, tx, hash, PurposeReset, now)
		if err != nil {
			return err
		}
		if u.DisabledAt != nil {
			return ErrTokenInvalid
		}
		t := now.UTC()
		if u.EmailVerifiedAt == nil {
			u.EmailVerifiedAt = &t
		}
		u.PasswordHash = newHash
		u.UpdatedAt = t
		if _, err := tx.ExecContext(ctx, "UPDATE users SET password_hash = ?, email_verified_at = ?, updated_at = ? WHERE id = ?",
			newHash, nullTime(u.EmailVerifiedAt), t, u.ID); err != nil {
			return err
		}
		// 同じユーザーの未使用の再設定トークンも使えなくする
		if _, err := tx.ExecContext(ctx, "UPDATE email_tokens SET used_at = ? WHERE user_id = ? AND purpose = ? AND used_at IS NULL",
			t, u.ID, string(PurposeReset)); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT name FROM passkeys WHERE user_id = ? ORDER BY created_at, id FOR UPDATE", u.ID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				rows.Close()
				return err
			}
			removed = append(removed, n)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM passkeys WHERE user_id = ?", u.ID); err != nil {
			return err
		}
		return revokeUser(ctx, tx, u.ID, "")
	})
	if err != nil {
		return User{}, nil, err
	}
	return u, removed, nil
}

// CleanupPolicy は古い記録を消すときの保持期間。
type CleanupPolicy struct {
	Attempts   time.Duration // ログインの失敗の記録
	Tokens     time.Duration // 期限を過ぎたメールトークン
	Unverified time.Duration // メール確認が済まないままのアカウント
	RateLimits time.Duration // 回数の上限の窓（窓の長さ以上にする）
}

// Cleanup は期限切れのセッション・トークン・手続きと、古いメールトークンや失敗の記録、
// メール確認が済まないまま残ったアカウントを消す。
func (s *Store) Cleanup(ctx context.Context, now time.Time, p CleanupPolicy) error {
	t := now.UTC()
	for _, q := range []struct {
		sql string
		at  time.Time
	}{
		{"DELETE FROM auth_sessions WHERE expires_at <= ?", t},
		{"DELETE FROM oidc_access_tokens WHERE expires_at <= ?", t},
		{"DELETE FROM oidc_auth_requests WHERE expires_at <= ?", t},
		{"DELETE FROM webauthn_ceremonies WHERE expires_at <= ?", t},
		{"DELETE FROM email_tokens WHERE expires_at <= ?", t.Add(-p.Tokens)},
		{"DELETE FROM login_attempts WHERE created_at <= ?", t.Add(-p.Attempts)},
		{"DELETE FROM rate_limits WHERE window_start <= ?", t.Add(-p.RateLimits)},
		// 他人のアドレスで登録されたまま放置されたアカウントが、本人の登録を妨げ続けないように消す
		// （関連する行は外部キーの ON DELETE CASCADE で消える）
		{"DELETE FROM users WHERE email_verified_at IS NULL AND created_at <= ?", t.Add(-p.Unverified)},
	} {
		if _, err := s.db.ExecContext(ctx, q.sql, q.at); err != nil {
			return err
		}
	}
	return nil
}
