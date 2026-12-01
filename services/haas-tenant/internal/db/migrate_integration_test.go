//go:build integration

package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

// newDB は HAAS_TENANT_TEST_DSN の MySQL に使い捨てのデータベースを作る。
func newDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("HAAS_TENANT_TEST_DSN")
	if dsn == "" {
		t.Skip("HAAS_TENANT_TEST_DSN がないため結合試験を飛ばします")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4)
	rand.Read(b)
	name := "haas_tenant_mig_" + hex.EncodeToString(b)
	admin, err := Open(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"); err != nil {
		t.Fatal(err)
	}
	cfg.DBName = name
	d, err := Open(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		d.Close()
		admin.Exec("DROP DATABASE " + name)
		admin.Close()
	})
	return d
}

// schema は表・列・索引の定義を文字列にする（比べるため）。
func schema(t *testing.T, d *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT CONCAT_WS('|', table_name, column_name, column_type, is_nullable, IFNULL(column_default, 'NULL'), extra)
		 FROM information_schema.columns WHERE table_schema = DATABASE() ORDER BY table_name, ordinal_position`,
		`SELECT CONCAT_WS('|', table_name, index_name, seq_in_index, column_name, non_unique)
		 FROM information_schema.statistics WHERE table_schema = DATABASE() ORDER BY table_name, index_name, seq_in_index`,
		`SELECT CONCAT_WS('|', version, name) FROM schema_migrations ORDER BY version`,
		`SELECT CONCAT('steps:', COUNT(*)) FROM schema_migration_steps`,
		`SELECT CONCAT_WS('|', 'lock', name) FROM global_locks ORDER BY name`,
	} {
		rows, err := d.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			rows.Scan(&s)
			b.WriteString(s + "\n")
		}
		rows.Close()
	}
	return b.String()
}

var errCrash = errors.New("ここで落ちた")

// どの文の直後（記録の前）で落ちても、次の起動で最後まで適用でき、何度流しても同じ結果になる
func TestMigrateResumesAfterCrash(t *testing.T) {
	ctx := context.Background()
	ref := newDB(t)
	if err := Migrate(ctx, ref); err != nil {
		t.Fatal(err)
	}
	want := schema(t, ref)

	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		for step := range splitStatements(m.sql) {
			t.Run(fmt.Sprintf("%d-%d", m.version, step), func(t *testing.T) {
				d := newDB(t)
				afterStep = func(v, s int) error {
					if v == m.version && s == step {
						return errCrash
					}
					return nil
				}
				err := Migrate(ctx, d)
				afterStep = func(int, int) error { return nil }
				if !errors.Is(err, errCrash) {
					t.Fatalf("落ちるはずの Migrate: %v", err)
				}
				for range 2 {
					if err := Migrate(ctx, d); err != nil {
						t.Fatalf("やり直しの Migrate: %v", err)
					}
				}
				if got := schema(t, d); got != want {
					t.Fatalf("やり直した結果が違う\n got:\n%s\nwant:\n%s", got, want)
				}
			})
		}
	}
}

// 同時に起動しても、名前付きロック（haas_tenant_migrate）で直列化され、どちらも成功する
func TestMigrateConcurrent(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	errs := make(chan error, 3)
	for range 3 {
		go func() { errs <- Migrate(ctx, d) }()
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	ms, _ := loadMigrations()
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&n); err != nil || n != len(ms) {
		t.Fatalf("schema_migrations: %d %v（%d 件のはず）", n, err, len(ms))
	}
	// NaaS の tenant のロック（naas_tenant_migrate）とは名前が別なので、同じ MySQL で NaaS が適用中でも待たない
	conn, err := d.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var got int
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK('naas_tenant_migrate', 0)").Scan(&got); err != nil || got != 1 {
		t.Fatalf("NaaS のロック: %d %v", got, err)
	}
	if err := Migrate(ctx, d); err != nil {
		t.Fatalf("NaaS のロックを持っていても HaaS のマイグレーションは進むはず: %v", err)
	}
	conn.ExecContext(ctx, "SELECT RELEASE_LOCK('naas_tenant_migrate')")
}

// 001 だけを適用済みの DB（002 より前に起動した開発環境など）にも 002 を足せる
func TestMigrateFrom001(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	afterStep = func(v, s int) error {
		if v == 2 {
			return errCrash
		}
		return nil
	}
	err := Migrate(ctx, d)
	afterStep = func(int, int) error { return nil }
	if !errors.Is(err, errCrash) {
		t.Fatalf("002 の手前で止まらない: %v", err)
	}
	// 002 の文の記録を消し、列も消して「001 だけ適用済み」にする
	if _, err := d.Exec("DELETE FROM schema_migration_steps WHERE version = 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("ALTER TABLE instances DROP COLUMN settings_changed_at"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO instances (id, headscale_id, owner_id, owner_email, owner_name, status, settings, note, created_at, updated_at)
		VALUES ('A0000000000000000000000001', 'old-box', 'u', 'u@example.test', '', 'running', '{}', '', NOW(6), NOW(6))`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	var isNull bool
	if err := d.QueryRow("SELECT settings_changed_at IS NULL FROM instances WHERE id = 'A0000000000000000000000001'").Scan(&isNull); err != nil || !isNull {
		t.Fatalf("既存の行: %v %v", isNull, err)
	}
}

// 003 の前からあるジョブ：終わったものの finished_at は updated_at、started_at は最初の job_started の時刻
func TestMigrate003Backfill(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	afterStep = func(v, s int) error {
		if v == 3 {
			return errCrash
		}
		return nil
	}
	err := Migrate(ctx, d)
	afterStep = func(int, int) error { return nil }
	if !errors.Is(err, errCrash) {
		t.Fatalf("003 の手前で止まらない: %v", err)
	}
	// 003 の最初の文（job_logs を作る）だけが走った状態に、前からあるデータを入れる
	for _, q := range []string{
		`INSERT INTO instances (id, headscale_id, owner_id, owner_email, owner_name, status, settings, note, created_at, updated_at)
		VALUES ('A0000000000000000000000001', 'old-box', 'u', 'u@example.test', '', 'running', '{}', '', NOW(6), NOW(6))`,
		`INSERT INTO jobs (id, instance_id, type, status, attempts, created_at, updated_at) VALUES
		('J0000000000000000000000001', 'A0000000000000000000000001', 'provision', 'succeeded', 1, NOW(6), NOW(6)),
		('J0000000000000000000000002', 'A0000000000000000000000001', 'reconfigure', 'failed', 3, NOW(6), NOW(6)),
		('J0000000000000000000000003', 'A0000000000000000000000001', 'reconfigure', 'queued', 0, NOW(6), NOW(6))`,
		`INSERT INTO instance_events (id, instance_id, actor_id, actor_role, type, detail, created_at) VALUES
		('E0000000000000000000000001', 'A0000000000000000000000001', 'w1', 'system', 'job_started', '{"job_id":"J0000000000000000000000001"}', '2026-01-02 03:04:05'),
		('E0000000000000000000000002', 'A0000000000000000000000001', 'w1', 'system', 'job_started', '{"job_id":"J0000000000000000000000001"}', '2026-01-02 04:00:00')`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	// 008 / 004：前からあるジョブの runs は attempts
	var mismatch int
	if err := d.QueryRow("SELECT COUNT(*) FROM jobs WHERE runs <> attempts").Scan(&mismatch); err != nil || mismatch != 0 {
		t.Errorf("runs が attempts で埋まらない: %d %v", mismatch, err)
	}
	for id, want := range map[string]string{
		"J0000000000000000000000001": "2026-01-02 03:04:05/true",
		"J0000000000000000000000002": "/true",
		"J0000000000000000000000003": "/false",
	} {
		var started sql.NullString
		var finished bool
		if err := d.QueryRow("SELECT DATE_FORMAT(started_at, '%Y-%m-%d %H:%i:%s'), finished_at <=> updated_at FROM jobs WHERE id = ?", id).
			Scan(&started, &finished); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%s/%v", started.String, finished); got != want {
			t.Errorf("%s の started_at/finished_at = %s, want %s", id, got, want)
		}
	}
}
