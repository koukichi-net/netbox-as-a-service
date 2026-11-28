package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

// BeginLoginAttempt はパスワードを照合する前に試行の行を入れ、その ID と、それより前の試行
// （since より後の失敗と、ほかのリクエストが照合中のもの）の時刻を返す。
// 行の追加と数え上げはメールアドレスごとの名前付きロックの中で行うので、同じメールアドレスへの同時の
// リクエストも 1 本ずつ順に並び、前のリクエストの行を必ず数えに入れる（ロックの判定をすり抜けられない）。
// 照合（argon2）はロックの外で行う。
func (s *Store) BeginLoginAttempt(ctx context.Context, email, ip string, at, since time.Time) (int64, []time.Time, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer conn.Close()
	sum := sha256.Sum256([]byte(email))
	name := "naas_auth_login_" + hex.EncodeToString(sum[:20])
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 10)", name).Scan(&got); err != nil {
		return 0, nil, err
	}
	if !got.Valid || got.Int64 != 1 {
		return 0, nil, errors.New("ログインの試行のロックを 10 秒以内に取れませんでした")
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "SELECT RELEASE_LOCK(?)", name) //nolint:errcheck

	res, err := conn.ExecContext(ctx, "INSERT INTO login_attempts (email, ip, created_at) VALUES (?, ?, ?)", email, ip, at.UTC())
	if err != nil {
		return 0, nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, nil, err
	}
	rows, err := conn.QueryContext(ctx, "SELECT created_at FROM login_attempts WHERE email = ? AND id < ? AND created_at > ? ORDER BY id",
		email, id, since.UTC())
	if err != nil {
		return id, nil, err
	}
	defer rows.Close()
	var prior []time.Time
	for rows.Next() {
		var t time.Time
		if err := rows.Scan(&t); err != nil {
			return id, nil, err
		}
		prior = append(prior, t)
	}
	return id, prior, rows.Err()
}

// DeleteLoginAttempt は 1 件の試行を消す（ロック中で照合しなかったとき、照合に成功したとき）。
func (s *Store) DeleteLoginAttempt(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM login_attempts WHERE id = ?", id)
	return err
}

// ClearLoginFailuresUpTo はログインに成功したときに、その試行までの失敗の記録を消す。
// あとから始まった同時の試行（攻撃の途中のもの）は残す。
func (s *Store) ClearLoginFailuresUpTo(ctx context.Context, email string, id int64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM login_attempts WHERE email = ? AND id <= ?", email, id)
	return err
}

// ClearLoginFailures はメールアドレスの失敗の記録をすべて消す（パスワードを再設定したとき）。
func (s *Store) ClearLoginFailures(ctx context.Context, email string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM login_attempts WHERE email = ?", email)
	return err
}

// HitRateLimit は bucket の、windowStart から始まる窓の回数を 1 増やし、増やしたあとの回数を返す。
// 同時に増えた分も含めて数えるので、上限の判定は控えめ（厳しめ）になる。
func (s *Store) HitRateLimit(ctx context.Context, bucket [32]byte, windowStart time.Time) (int, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO rate_limits (bucket, window_start, hits) VALUES (?, ?, 1)
		ON DUPLICATE KEY UPDATE hits = hits + 1`, bucket[:], windowStart.UTC()); err != nil {
		return 0, err
	}
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT hits FROM rate_limits WHERE bucket = ? AND window_start = ?", bucket[:], windowStart.UTC()).Scan(&n)
	return n, err
}
