// Package store は naas_notify の messages 表を扱う。
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/telemetry"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Message struct {
	ID             string
	IdempotencyKey string
	Template       string
	To             string
	Subject        string
	Data           map[string]string
	Status         string
	Attempts       int
	LastError      *string
	NextAttemptAt  *time.Time
	CreatedAt      time.Time
	SentAt         *time.Time
}

type Store struct{ DB *sql.DB }

func (s *Store) Ping(ctx context.Context) error { return s.DB.PingContext(ctx) }

// Open は DSN に parseTime と UTC の設定を加えて接続する。
func Open(dsn string) (*sql.DB, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("DB_DSN を読めません: %w", err)
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params["time_zone"] = "'+00:00'"
	if _, ok := cfg.Params["charset"]; !ok {
		cfg.Params["charset"] = "utf8mb4"
	}
	// Params に足した charset はドライバーが DSN を解釈するときにだけ文字コードとして扱うので、
	// 以前の sql.Open("mysql", cfg.FormatDSN()) と同じになるよう、DSN に戻して読み直す
	// （そのまま NewConnector に渡すと charset をシステム変数として SET し、Error 1193 で接続できない）
	cfg, err = mysql.ParseDSN(cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	conn, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	// 問い合わせごとに client span（「操作 表」、db.namespace は DB 名）を作り、遅い問い合わせとエラーは親の span の
	// イベントにもする（記録中の span の下だけ。docs/otel-design.md 3.2。OpenTelemetry が無効なら conn のまま）
	db := sql.OpenDB(telemetry.WrapConnectorNamespace(conn, cfg.DBName))
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	return db, nil
}

// Migrate は埋め込みの SQL を番号順に適用する。複数起動しても GET_LOCK で 1 つずつ進める。
func (s *Store) Migrate(ctx context.Context) error {
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK('naas_notify_migrate', 60)").Scan(&got); err != nil {
		return err
	}
	if !got.Valid || got.Int64 != 1 {
		return errors.New("マイグレーションのロックを取れません")
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "SELECT RELEASE_LOCK('naas_notify_migrate')")

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
  version VARCHAR(100) NOT NULL PRIMARY KEY,
  applied_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		return err
	}
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		version := strings.TrimSuffix(strings.TrimPrefix(name, "migrations/"), ".sql")
		var n int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE version = ?", version).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		body, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		for _, stmt := range splitSQL(string(body)) {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations (version, applied_at) VALUES (?, UTC_TIMESTAMP(6))", version); err != nil {
			return err
		}
	}
	return nil
}

func splitSQL(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ";\n") {
		if p = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(p), ";")); p != "" {
			out = append(out, p)
		}
	}
	return out
}

type NewMessage struct {
	ID             string
	IdempotencyKey string
	Template       string
	To             string
	Subject        string
	Data           map[string]string
}

// Enqueue は 1 通を積む。同じ idempotency_key がすでにあれば、そのメッセージを返す（created は false）。
func (s *Store) Enqueue(ctx context.Context, m NewMessage) (msg *Message, created bool, err error) {
	data, err := json.Marshal(m.Data)
	if err != nil {
		return nil, false, err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO messages
  (id, idempotency_key, template, to_addr, subject, data, status, attempts, next_attempt_at, created_at)
  VALUES (?, ?, ?, ?, ?, ?, 'queued', 0, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`,
		m.ID, m.IdempotencyKey, m.Template, m.To, m.Subject, data)
	if err == nil {
		return &Message{ID: m.ID, IdempotencyKey: m.IdempotencyKey, Template: m.Template, To: m.To, Subject: m.Subject, Status: "queued"}, true, nil
	}
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != 1062 {
		return nil, false, err
	}
	existing, err := s.byKey(ctx, m.IdempotencyKey)
	if err != nil {
		return nil, false, err
	}
	return existing, false, nil
}

const listCols = `id, idempotency_key, template, to_addr, subject, status, attempts, last_error, next_attempt_at, created_at, sent_at`

func scanMeta(sc interface{ Scan(...any) error }) (*Message, error) {
	var m Message
	var lastErr sql.NullString
	var next, sent sql.NullTime
	if err := sc.Scan(&m.ID, &m.IdempotencyKey, &m.Template, &m.To, &m.Subject, &m.Status, &m.Attempts, &lastErr, &next, &m.CreatedAt, &sent); err != nil {
		return nil, err
	}
	if lastErr.Valid {
		m.LastError = &lastErr.String
	}
	if next.Valid {
		t := next.Time.UTC()
		m.NextAttemptAt = &t
	}
	if sent.Valid {
		t := sent.Time.UTC()
		m.SentAt = &t
	}
	m.CreatedAt = m.CreatedAt.UTC()
	return &m, nil
}

func (s *Store) byKey(ctx context.Context, key string) (*Message, error) {
	return scanMeta(s.DB.QueryRowContext(ctx, "SELECT "+listCols+" FROM messages WHERE idempotency_key = ?", key))
}

// Get は本文の data を除いた 1 件を返す。
func (s *Store) Get(ctx context.Context, id string) (*Message, error) {
	return scanMeta(s.DB.QueryRowContext(ctx, "SELECT "+listCols+" FROM messages WHERE id = ?", id))
}

// List は新しい順に返す。data は読まない。
func (s *Store) List(ctx context.Context, status string, page, perPage int) ([]*Message, int, error) {
	where, args := "", []any{}
	if status != "" {
		where, args = " WHERE status = ?", append(args, status)
	}
	var total int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT "+listCols+" FROM messages"+where+" ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?",
		append(args, perPage, (page-1)*perPage)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := []*Message{}
	for rows.Next() {
		m, err := scanMeta(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, m)
	}
	return items, total, rows.Err()
}

// Claim は送信時刻を過ぎた queued を 1 件、行ロック（FOR UPDATE SKIP LOCKED）で取り出す。
// 取り出した行は attempts を 1 増やし、next_attempt_at を lease だけ先に送る。
// これで、ほかのワーカーは lease が切れるまでこの行を取らない（送信中に落ちたときは lease 後に再送される）。
func (s *Store) Claim(ctx context.Context, lease time.Duration) (*Message, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var m Message
	var data []byte
	err = tx.QueryRowContext(ctx, `SELECT id, idempotency_key, template, to_addr, subject, data, attempts
  FROM messages
  WHERE status = 'queued' AND next_attempt_at <= UTC_TIMESTAMP(6)
  ORDER BY next_attempt_at, id
  LIMIT 1
  FOR UPDATE SKIP LOCKED`).Scan(&m.ID, &m.IdempotencyKey, &m.Template, &m.To, &m.Subject, &data, &m.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages
  SET attempts = attempts + 1, next_attempt_at = UTC_TIMESTAMP(6) + INTERVAL ? MICROSECOND
  WHERE id = ?`, lease.Microseconds(), m.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	m.Attempts++
	m.Status = "queued"
	if len(data) > 0 && string(data) != "null" {
		if err := json.Unmarshal(data, &m.Data); err != nil {
			return nil, fmt.Errorf("data を読めません: %w", err)
		}
	}
	return &m, nil
}

// ErrLost は、別のワーカーが同じ行を取り直したなどで、更新の対象がなくなったことを表す。
var ErrLost = errors.New("メッセージの状態が変わっていました")

// MarkSent は送信済みにし、data を消す（初期パスワードを残さない）。
func (s *Store) MarkSent(ctx context.Context, id string, attempts int) error {
	return s.update(ctx, `UPDATE messages
  SET status = 'sent', data = NULL, last_error = NULL, next_attempt_at = NULL, sent_at = UTC_TIMESTAMP(6)
  WHERE id = ? AND attempts = ? AND status = 'queued'`, id, attempts)
}

// MarkRetry は失敗を記録し、delay 後に再送する。
func (s *Store) MarkRetry(ctx context.Context, id string, attempts int, lastErr string, delay time.Duration) error {
	return s.update(ctx, `UPDATE messages
  SET last_error = ?, next_attempt_at = UTC_TIMESTAMP(6) + INTERVAL ? MICROSECOND
  WHERE id = ? AND attempts = ? AND status = 'queued'`, truncate(lastErr), delay.Microseconds(), id, attempts)
}

// MarkFailed は再送をあきらめる。data は管理者が再送できるよう残し、PurgeFailedData が保存期間のあとで消す。
func (s *Store) MarkFailed(ctx context.Context, id string, attempts int, lastErr string) error {
	return s.update(ctx, `UPDATE messages
  SET status = 'failed', last_error = ?, next_attempt_at = NULL, failed_at = UTC_TIMESTAMP(6)
  WHERE id = ? AND attempts = ? AND status = 'queued'`, truncate(lastErr), id, attempts)
}

var (
	ErrNotFound   = errors.New("メッセージがありません")
	ErrNotFailed  = errors.New("メッセージが failed ではありません")
	ErrDataPurged = errors.New("メッセージの data が消えています")
)

// Retry は failed の行を queued に戻し、すぐに送る（再送の回数は数え直す）。
// data が保存期間を過ぎて消えていれば ErrDataPurged を返す。
func (s *Store) Retry(ctx context.Context, id string) error {
	err := s.update(ctx, `UPDATE messages
  SET status = 'queued', attempts = 0, next_attempt_at = UTC_TIMESTAMP(6), failed_at = NULL
  WHERE id = ? AND status = 'failed' AND data IS NOT NULL`, id)
	if !errors.Is(err, ErrLost) {
		return err
	}
	var status string
	var hasData bool
	err = s.DB.QueryRowContext(ctx, "SELECT status, data IS NOT NULL FROM messages WHERE id = ?", id).Scan(&status, &hasData)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	case status != "failed":
		return ErrNotFailed
	default:
		return ErrDataPurged
	}
}

// cleanupBatch は 1 回の文で更新・削除する行の上限（長いロックを避ける）。
const cleanupBatch = 1000

// PurgeFailedData は failed になってから retention を過ぎた行の data を消し、消した件数を返す。
func (s *Store) PurgeFailedData(ctx context.Context, retention time.Duration) (int64, error) {
	return s.batched(ctx, `UPDATE messages SET data = NULL
  WHERE status = 'failed' AND data IS NOT NULL AND failed_at < UTC_TIMESTAMP(6) - INTERVAL ? MICROSECOND
  LIMIT ?`, retention.Microseconds())
}

// DeleteOld は送信か失敗から retention を過ぎた sent / failed の行を消し、消した件数を返す。
func (s *Store) DeleteOld(ctx context.Context, retention time.Duration) (int64, error) {
	us := retention.Microseconds()
	sent, err := s.batched(ctx, `DELETE FROM messages
  WHERE status = 'sent' AND sent_at < UTC_TIMESTAMP(6) - INTERVAL ? MICROSECOND LIMIT ?`, us)
	if err != nil {
		return sent, err
	}
	failed, err := s.batched(ctx, `DELETE FROM messages
  WHERE status = 'failed' AND failed_at < UTC_TIMESTAMP(6) - INTERVAL ? MICROSECOND LIMIT ?`, us)
	return sent + failed, err
}

func (s *Store) batched(ctx context.Context, q string, arg any) (int64, error) {
	var total int64
	for {
		res, err := s.DB.ExecContext(ctx, q, arg, cleanupBatch)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < cleanupBatch {
			return total, nil
		}
	}
}

func (s *Store) update(ctx context.Context, q string, args ...any) error {
	res, err := s.DB.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrLost
	}
	return nil
}

func truncate(s string) string {
	if r := []rune(s); len(r) > 1000 {
		return string(r[:1000])
	}
	return s
}
