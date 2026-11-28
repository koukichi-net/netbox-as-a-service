package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

const migrateLockName = "naas_auth_migrate"

// Migrate は埋め込みの SQL を順に適用する。複数のプロセスが同時に起動しても二重に適用しないよう、
// GET_LOCK で排他する。
func Migrate(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 60)", migrateLockName).Scan(&got); err != nil {
		return fmt.Errorf("マイグレーションのロックを取れません: %w", err)
	}
	if !got.Valid || got.Int64 != 1 {
		return fmt.Errorf("マイグレーションのロックを 60 秒以内に取れませんでした")
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "SELECT RELEASE_LOCK(?)", migrateLockName) //nolint:errcheck

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    VARCHAR(255) CHARACTER SET ascii NOT NULL PRIMARY KEY,
		applied_at DATETIME(6) NOT NULL
	) ENGINE=InnoDB`); err != nil {
		return err
	}

	applied := map[string]bool{}
	rows, err := conn.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return err
	}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		version := strings.TrimSuffix(strings.TrimPrefix(name, "migrations/"), ".sql")
		if applied[version] {
			continue
		}
		b, err := migrationFS.ReadFile(name)
		if err != nil {
			return err
		}
		// MySQL の DDL は暗黙にコミットされるため、トランザクションでは囲まない。
		// 途中で落ちてもやり直せるよう、各文は冪等に書くか、@if の条件を付ける
		for _, stmt := range SplitStatements(string(b)) {
			run, err := stmt.Guard.holds(ctx, conn)
			if err != nil {
				return fmt.Errorf("マイグレーション %s の条件（%s）を確かめられません: %w", version, stmt.Guard, err)
			}
			if !run {
				continue
			}
			if _, err := conn.ExecContext(ctx, stmt.SQL); err != nil {
				return fmt.Errorf("マイグレーション %s の適用に失敗しました: %w", version, err)
			}
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)",
			version, time.Now().UTC()); err != nil {
			return err
		}
	}
	return nil
}

// Statement はマイグレーションの 1 文。Guard が空でなければ、条件を満たすときだけ実行する。
type Statement struct {
	SQL   string
	Guard Guard
}

// Guard は文の直前の行「-- @if <条件> <表> [<列か索引>]」で書く実行の条件。
// MySQL 8.4 には ADD COLUMN IF NOT EXISTS などがないため、information_schema を見て判定する。
//
//	table_exists T / table_missing T
//	column_exists T C / column_missing T C
//	index_exists T I / index_missing T I
type Guard struct {
	Kind string
	Args []string
}

func (g Guard) String() string {
	if g.Kind == "" {
		return ""
	}
	return strings.Join(append([]string{g.Kind}, g.Args...), " ")
}

var guardArgs = map[string]int{
	"table_exists": 1, "table_missing": 1,
	"column_exists": 2, "column_missing": 2,
	"index_exists": 2, "index_missing": 2,
}

func parseGuard(src string) (Guard, error) {
	f := strings.Fields(src)
	if len(f) == 0 {
		return Guard{}, fmt.Errorf("@if の条件がありません")
	}
	n, ok := guardArgs[f[0]]
	if !ok {
		return Guard{}, fmt.Errorf("@if の条件 %q は使えません", f[0])
	}
	if len(f)-1 != n {
		return Guard{}, fmt.Errorf("@if %s の引数は %d 個にしてください", f[0], n)
	}
	return Guard{Kind: f[0], Args: f[1:]}, nil
}

type rowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// holds は条件を満たすかを返す。条件がなければ常に true。
func (g Guard) holds(ctx context.Context, q rowQueryer) (bool, error) {
	if g.Kind == "" {
		return true, nil
	}
	var query string
	switch g.Kind {
	case "table_exists", "table_missing":
		query = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?"
	case "column_exists", "column_missing":
		query = "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?"
	case "index_exists", "index_missing":
		query = "SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?"
	default:
		return false, fmt.Errorf("未知の条件 %q", g.Kind)
	}
	args := make([]any, len(g.Args))
	for i, a := range g.Args {
		args[i] = a
	}
	var n int
	if err := q.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, err
	}
	exists := n > 0
	if strings.HasSuffix(g.Kind, "_missing") {
		return !exists, nil
	}
	return exists, nil
}

// SplitStatements は SQL ファイルを文ごとに分ける。行末の ; を区切りとみなし、-- で始まる行は捨てる。
// ただし「-- @if ...」の行は、次の文の実行の条件として読む（書き方が誤っていれば panic する。埋め込みの SQL はテストで確かめる）。
// 文字列リテラル内の ; は扱わないので、マイグレーションではそのような書き方をしない。
func SplitStatements(src string) []Statement {
	var out []Statement
	var cur strings.Builder
	var guard Guard
	flush := func() {
		s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(cur.String()), ";"))
		if s != "" {
			out = append(out, Statement{SQL: s, Guard: guard})
		}
		guard = Guard{}
		cur.Reset()
	}
	for _, line := range strings.Split(src, "\n") {
		t := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(t, "-- @if "); ok {
			g, err := parseGuard(rest)
			if err != nil {
				panic(fmt.Sprintf("マイグレーションの @if が正しくありません: %v", err))
			}
			guard = g
			continue
		}
		if t == "" || strings.HasPrefix(t, "--") {
			continue
		}
		cur.WriteString(line)
		cur.WriteString("\n")
		if strings.HasSuffix(t, ";") {
			flush()
		}
	}
	flush()
	return out
}

// MigrationSQL は埋め込みのマイグレーションの中身を返す（テスト用）。
func MigrationSQL(version string) (string, error) {
	b, err := migrationFS.ReadFile("migrations/" + version + ".sql")
	return string(b), err
}
