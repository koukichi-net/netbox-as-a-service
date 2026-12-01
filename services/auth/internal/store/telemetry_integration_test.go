//go:build integration

package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/go-sql-driver/mysql"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// OpenTelemetry を有効にした状態で、実際の MySQL に接続、マイグレーション、問い合わせができる
// （WrapConnector がドライバーの振る舞いを変えない）。遅い問い合わせとエラーは span のイベントになる。
// 接続先は AUTH_TEST_MYSQL_DSN（scripts/integration.sh が渡す）。
func TestTelemetryWithMySQL(t *testing.T) {
	root := os.Getenv("AUTH_TEST_MYSQL_DSN")
	if root == "" {
		t.Skip("AUTH_TEST_MYSQL_DSN が未設定のため結合テストを飛ばします（make test-integration で実行）")
	}
	coll := startOTelCollector(t)
	tel, err := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "it"})
	if err != nil || !telemetry.Enabled() {
		t.Fatalf("Setup: %v", err)
	}
	defer tel.Shutdown(context.Background())

	admin, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	b := make([]byte, 6)
	rand.Read(b)
	name := "naas_auth_otel_" + hex.EncodeToString(b)
	if _, err := admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP DATABASE IF EXISTS " + name)
	cfg, err := mysql.ParseDSN(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = name
	d, err := Open(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	ctx, span := telemetry.StartRoot(context.Background(), "it")
	if err := Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	exerciseOTelDB(t, ctx, d)
	telemetry.End(span, nil)
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkOTelDBEvents(t, coll)
}

// otelCollector は OTLP/HTTP の受け口の代わり。受けた span を貯める。
type otelCollector struct {
	mu    sync.Mutex
	spans []*tracepb.Span
}

func startOTelCollector(t *testing.T) *otelCollector {
	t.Helper()
	c := &otelCollector{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			b, _ := io.ReadAll(r.Body)
			var req coltracepb.ExportTraceServiceRequest
			if err := proto.Unmarshal(b, &req); err != nil {
				t.Errorf("unmarshal: %v", err)
			}
			c.mu.Lock()
			for _, rs := range req.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					c.spans = append(c.spans, ss.Spans...)
				}
			}
			c.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	t.Cleanup(srv.Close)
	t.Setenv(telemetry.EndpointEnv, srv.URL)
	return c
}

// checkOTelDBEvents は、根の span "it" に、存在しない表を読んだエラーのイベントが
// エラーの番号だけで載っていて、SQL の本文が載っていないことを確かめる。
func checkOTelDBEvents(t *testing.T, c *otelCollector) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	found := false
	for _, s := range c.spans {
		if s.Name != "it" {
			continue
		}
		for _, ev := range s.Events {
			for _, kv := range ev.Attributes {
				if v := kv.Value.GetStringValue(); strings.Contains(v, "no_such_table") || strings.Contains(v, "SELECT *") {
					t.Errorf("イベントに SQL の本文がある: %s=%s", kv.Key, v)
				}
				if ev.Name == "db.error" && kv.Key == "error.type" && kv.Value.GetStringValue() == "mysql_1146" {
					found = true
				}
			}
		}
	}
	if !found {
		t.Errorf("db.error（mysql_1146）のイベントがない（span %d 本）", len(c.spans))
	}
}

// exerciseOTelDB は、包んだ接続で、引数つきの問い合わせ（準備した文）、トランザクション、
// 存在しない表へのエラーを流す。エラーは *mysql.MySQLError のまま返ること。
func exerciseOTelDB(t *testing.T, ctx context.Context, d *sql.DB) {
	t.Helper()
	var n int
	if err := d.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name <> ?", "x").Scan(&n); err != nil || n == 0 {
		t.Fatalf("表の数 %d: %v", n, err)
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "SELECT ?", 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	_, err = d.ExecContext(ctx, "SELECT * FROM no_such_table_for_otel WHERE id = ?", 1)
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != 1146 {
		t.Fatalf("MySQL のエラーがそのまま返らない: %v", err)
	}
}
