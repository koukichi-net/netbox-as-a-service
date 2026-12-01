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

// newDB は TENANT_TEST_DSN の MySQL に使い捨てのデータベースを作る。
func newDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TENANT_TEST_DSN")
	if dsn == "" {
		t.Skip("TENANT_TEST_DSN がないため結合試験を飛ばします")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4)
	rand.Read(b)
	name := "naas_tenant_mig_" + hex.EncodeToString(b)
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

// 旧版（文ごとの記録がない）で 001 を適用済みの DB にも、002 以降を足せる
func TestMigrateFromVersion1(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	ms, _ := loadMigrations()
	if _, err := d.Exec(`CREATE TABLE schema_migrations (version INT NOT NULL PRIMARY KEY, name VARCHAR(255) NOT NULL,
		applied_at DATETIME(6) NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		t.Fatal(err)
	}
	for _, st := range splitStatements(ms[0].sql) {
		if _, err := d.Exec(strings.Replace(st, "IF NOT EXISTS ", "", 1)); err != nil {
			t.Fatal(err)
		}
	}
	d.Exec("INSERT INTO schema_migrations VALUES (1, ?, NOW(6))", ms[0].name)
	// 旧版のデータ：failed のインスタンスと失敗したジョブ
	d.Exec(`INSERT INTO instances (id, netbox_id, owner_id, owner_email, owner_name, status, plugins, note, created_at, updated_at)
		VALUES ('I0000000000000000000000001', 'old-box', 'u', 'u@example.test', '', 'failed', '[]', '', NOW(6), NOW(6))`)
	d.Exec(`INSERT INTO jobs (id, instance_id, type, status, attempts, created_at, updated_at) VALUES
		('J0000000000000000000000001', 'I0000000000000000000000001', 'provision', 'succeeded', 1, NOW(6) - INTERVAL 2 HOUR, NOW(6)),
		('J0000000000000000000000002', 'I0000000000000000000000001', 'reconfigure', 'failed', 3, NOW(6) - INTERVAL 1 HOUR, NOW(6))`)
	// 100 日前から動いているもの（期限は今から 30 日より前にしない）、構築に失敗しただけのもの（期限を付けない）
	d.Exec(`INSERT INTO instances (id, netbox_id, owner_id, owner_email, owner_name, status, plugins, note, created_at, updated_at) VALUES
		('I0000000000000000000000002', 'old-run', 'u', 'u@example.test', '', 'running', '[]', '', NOW(6) - INTERVAL 100 DAY, NOW(6)),
		('I0000000000000000000000003', 'old-fail', 'u', 'u@example.test', '', 'failed', '[]', '', NOW(6), NOW(6)),
		('I0000000000000000000000004', 'old-del', 'u', 'u@example.test', '', 'deleting', '[]', '', NOW(6), NOW(6)),
		('I0000000000000000000000005', 'old-wd', 'u', 'u@example.test', '', 'deleted', '[]', '', NOW(6), NOW(6))`)
	d.Exec(`INSERT INTO instance_events (id, instance_id, actor_id, actor_role, type, detail, created_at) VALUES
		('E0000000000000000000000001', 'I0000000000000000000000004', 'a1', 'admin', 'delete_requested', '{"from":"running","to":"deleting"}', NOW(6)),
		('E0000000000000000000000002', 'I0000000000000000000000005', 'u', 'user', 'deleted', '{"from":"pending","to":"deleted"}', NOW(6)),
		('E0000000000000000000000003', 'I0000000000000000000000001', 'w1', 'system', 'job_started', '{"job_id":"J0000000000000000000000001"}', '2026-01-02 03:04:05'),
		('E0000000000000000000000004', 'I0000000000000000000000001', 'w1', 'system', 'job_started', '{"job_id":"J0000000000000000000000001"}', '2026-01-02 04:00:00')`)
	d.Exec(`INSERT INTO jobs (id, instance_id, type, status, attempts, created_at, updated_at) VALUES
		('J0000000000000000000000003', 'I0000000000000000000000002', 'reconfigure', 'queued', 0, NOW(6), NOW(6))`)
	if err := Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	var last sql.NullString
	d.QueryRow("SELECT last_failed_job_id FROM instances").Scan(&last)
	if last.String != "J0000000000000000000000002" {
		t.Fatalf("last_failed_job_id が埋まらない: %v", last)
	}
	days := func(id string) sql.NullFloat64 {
		var v sql.NullFloat64
		d.QueryRow("SELECT TIMESTAMPDIFF(SECOND, UTC_TIMESTAMP(6), expires_at) / 86400 FROM instances WHERE id = ?", id).Scan(&v)
		return v
	}
	if v := days("I0000000000000000000000001"); !v.Valid || v.Float64 < 59.8 || v.Float64 > 60 {
		t.Errorf("稼働したことのある failed の期限（残り日数）: %v", v)
	}
	if v := days("I0000000000000000000000002"); !v.Valid || v.Float64 < 29.9 || v.Float64 > 30.1 {
		t.Errorf("古い running の期限（残り日数）: %v", v)
	}
	if v := days("I0000000000000000000000003"); v.Valid {
		t.Errorf("構築に失敗しただけのものに期限が付いた: %v", v)
	}
	// 既存のインスタンスは MCP サーバーを無効のままにする（勝手に構成を変えない）
	var mcpOn, prevMCP int
	d.QueryRow("SELECT COUNT(*), COUNT(previous_mcp_enabled) FROM instances WHERE mcp_enabled <> 0").Scan(&mcpOn, &prevMCP)
	if mcpOn != 0 || prevMCP != 0 {
		t.Errorf("既存の行で mcp_enabled が有効になった: %d 件（previous_mcp_enabled あり %d 件）", mcpOn, prevMCP)
	}
	// 007：終わったジョブの finished_at は updated_at、started_at は最初の job_started の時刻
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
	// 008 / 004：前からあるジョブの runs は attempts
	var mismatch int
	if err := d.QueryRow("SELECT COUNT(*) FROM jobs WHERE runs <> attempts").Scan(&mismatch); err != nil || mismatch != 0 {
		t.Errorf("runs が attempts で埋まらない: %d %v", mismatch, err)
	}
	for id, want := range map[string]string{"I0000000000000000000000004": "admin", "I0000000000000000000000005": "withdrawn", "I0000000000000000000000002": ""} {
		var r sql.NullString
		d.QueryRow("SELECT delete_reason FROM instances WHERE id = ?", id).Scan(&r)
		if r.String != want {
			t.Errorf("%s の delete_reason = %q, want %q", id, r.String, want)
		}
	}
}
