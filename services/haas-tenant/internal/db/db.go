// Package db は MySQL への接続とマイグレーションを扱う。
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/telemetry"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Open は DSN に必要な設定を足して接続する。
// 時刻は UTC、分離レベルは READ COMMITTED（SKIP LOCKED と組み合わせてギャップロックを避ける）。
func Open(dsn string) (*sql.DB, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("DB_DSN を解釈できません: %w", err)
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	// UPDATE の件数を「変わった行」ではなく「一致した行」で数える
	cfg.ClientFoundRows = true
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params["time_zone"] = "'+00:00'"
	cfg.Params["transaction_isolation"] = "'READ-COMMITTED'"
	cfg.Collation = "utf8mb4_0900_ai_ci"

	conn, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	// 問い合わせごとに client span（「操作 表」、db.namespace は DB 名）を作り、遅い問い合わせとエラーは親の span の
	// イベントにもする（記録中の span の下だけ。docs/otel-design.md 3.2。OpenTelemetry が無効なら conn のまま）
	d := sql.OpenDB(telemetry.WrapConnectorNamespace(conn, cfg.DBName))
	d.SetMaxOpenConns(25)
	d.SetMaxIdleConns(10)
	d.SetConnMaxLifetime(30 * time.Minute)
	return d, nil
}

// WaitReady は DB が応答するまで待つ（起動直後の MySQL を待つため）。
func WaitReady(ctx context.Context, d *sql.DB, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		err := d.PingContext(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("DB に接続できません: %w", err)
		case <-time.After(time.Second):
		}
	}
}

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return nil, err
	}
	var ms []migration
	for _, e := range entries {
		v, _, ok := strings.Cut(e.Name(), "_")
		n, err := strconv.Atoi(v)
		if !ok || err != nil {
			return nil, fmt.Errorf("マイグレーションの名前が不正です: %s", e.Name())
		}
		b, err := migrations.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, err
		}
		ms = append(ms, migration{version: n, name: e.Name(), sql: string(b)})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].version < ms[j].version })
	return ms, nil
}

// Migrate は未適用のマイグレーションを順に適用する。
// 複数のプロセスが同時に起動しても二重に適用しないよう、名前付きロックで直列化する。
//
// MySQL の DDL は暗黙にコミットされ、1 つのマイグレーションをまとめて巻き戻せない。そこで文ごとに
// 適用済みを schema_migration_steps に記録し、途中で落ちても次の起動で続きから適用する。
// 文の実行と記録の間で落ちた場合は、その文をやり直して「すでにある」系のエラーになるので、
// やり直した最初の文に限って、それを適用済みとみなす。
func Migrate(ctx context.Context, d *sql.DB) error {
	ms, err := loadMigrations()
	if err != nil {
		return err
	}
	conn, err := d.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK('haas_tenant_migrate', 60)").Scan(&got); err != nil {
		return err
	}
	if !got.Valid || got.Int64 != 1 {
		return errors.New("マイグレーションのロックを取れません")
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "SELECT RELEASE_LOCK('haas_tenant_migrate')")

	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS schema_migrations (
			version INT NOT NULL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			applied_at DATETIME(6) NOT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS schema_migration_steps (
			version INT NOT NULL,
			step INT NOT NULL,
			applied_at DATETIME(6) NOT NULL,
			PRIMARY KEY (version, step)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	} {
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	applied, err := intSet(ctx, conn, "SELECT version FROM schema_migrations")
	if err != nil {
		return err
	}
	for _, m := range ms {
		if applied[m.version] {
			continue
		}
		done, err := intSet(ctx, conn, "SELECT step FROM schema_migration_steps WHERE version = ?", m.version)
		if err != nil {
			return err
		}
		first := true
		for i, stmt := range splitStatements(m.sql) {
			if done[i] {
				continue
			}
			_, err := conn.ExecContext(ctx, stmt)
			if err != nil && !(first && alreadyApplied(err)) {
				return fmt.Errorf("%s（%d 番目の文）: %w", m.name, i+1, err)
			}
			first = false
			if err := afterStep(m.version, i); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migration_steps (version, step, applied_at) VALUES (?, ?, ?)",
				m.version, i, time.Now().UTC()); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
			m.version, m.name, time.Now().UTC()); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "DELETE FROM schema_migration_steps WHERE version = ?", m.version); err != nil {
			return err
		}
	}
	return nil
}

// afterStep は文を実行してから記録するまでの間に呼ぶ。試験で「ここで落ちた」を作るために差し替える。
var afterStep = func(version, step int) error { return nil }

// alreadyApplied は、やり直した文がすでに適用済みだったことを示すエラーかどうか。
func alreadyApplied(err error) bool {
	var me *mysql.MySQLError
	if !errors.As(err, &me) {
		return false
	}
	switch me.Number {
	case 1050, // 表がすでにある
		1060, // 列がすでにある
		1061, // 索引の名前がすでにある
		1091, // 消す列・索引がない
		1826: // 外部キーの名前がすでにある
		return true
	}
	return false
}

type queryConn interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func intSet(ctx context.Context, q queryConn, query string, args ...any) (map[int]bool, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out[v] = true
	}
	return out, rows.Err()
}

// splitStatements は ";" で終わる行を区切りとして文に分ける。行頭の "--" はコメントとして除く。
func splitStatements(src string) []string {
	var out []string
	var cur strings.Builder
	for _, line := range strings.Split(src, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "--") {
			continue
		}
		cur.WriteString(line)
		cur.WriteString("\n")
		if strings.HasSuffix(t, ";") {
			s := strings.TrimSuffix(strings.TrimSpace(cur.String()), ";")
			out = append(out, s)
			cur.Reset()
		}
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}
