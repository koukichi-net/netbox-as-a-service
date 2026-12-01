package telemetry

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// span の名前（「操作 表」）。このリポジトリの実際の問い合わせ（services/*/internal の SQL）と、誤りやすい形。
func TestParseSQL(t *testing.T) {
	for _, tc := range []struct{ sql, want string }{
		// 実際の問い合わせ
		{"SELECT id, instance_id, type, status, attempts, worker_id FROM jobs WHERE (status = 'queued' AND run_after <= ?) OR (status = 'running' AND locked_until < ?) ORDER BY created_at, id LIMIT 1 FOR UPDATE", "SELECT jobs"},
		{"INSERT INTO job_logs (job_id, seq, attempt, ts, stage, stream, source, level, message) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?), (?, ?, ?, ?, ?, ?, ?, ?, ?)", "INSERT job_logs"},
		{"UPDATE instances SET api_key_enc = ?, api_key_prefix = ? WHERE id = ?", "UPDATE instances"},
		{"DELETE FROM job_logs WHERE job_id = ? ORDER BY seq LIMIT ?", "DELETE job_logs"},
		{"SELECT id, netbox_id, owner_id, status,\n\tcreated_at, (SELECT fj.type FROM jobs fj WHERE fj.id = instances.last_failed_job_id), " +
			"(SELECT (SELECT COUNT(*) FROM jobs q WHERE q.status = 'queued'\n\t\tAND (q.created_at < j.created_at OR (q.created_at = j.created_at AND q.id <= j.id)))\n\t" +
			"FROM jobs j WHERE j.instance_id = instances.id AND j.status = 'queued' ORDER BY j.created_at, j.id LIMIT 1) FROM instances WHERE id = ?", "SELECT instances"},
		{"SELECT s.id, s.amr, u.email FROM auth_sessions s JOIN users u ON u.id = s.user_id\n\t\tWHERE s.token_hash = ? AND s.expires_at > ?", "SELECT auth_sessions"},
		{"SELECT g.name FROM user_groups ug JOIN `groups` g ON g.id = ug.group_id WHERE ug.user_id = ?", "SELECT user_groups"},
		{"INSERT INTO `groups` (id, name, created_at) VALUES (?, ?, ?)", "INSERT groups"},
		{"INSERT IGNORE INTO secrets (name, value, created_at) VALUES (?, ?, ?)", "INSERT secrets"},
		{"INSERT INTO rate_limits (bucket, window_start, hits) VALUES (?, ?, 1) ON DUPLICATE KEY UPDATE hits = hits + 1", "INSERT rate_limits"},
		{"INSERT INTO outbox (id, idempotency_key, template, to_addr, data, attempts, next_attempt_at, created_at) VALUES (?, ?, ?, ?, ?, 0, ?, ?) ON DUPLICATE KEY UPDATE id = id", "INSERT outbox"},
		{"SELECT id, idempotency_key, template, to_addr, subject, data, attempts FROM messages WHERE status = 'queued' AND next_attempt_at <= UTC_TIMESTAMP(6) ORDER BY next_attempt_at, id LIMIT 1 FOR UPDATE SKIP LOCKED", "SELECT messages"},
		{"DELETE FROM messages WHERE status = 'sent' AND sent_at < UTC_TIMESTAMP(6) - INTERVAL ? MICROSECOND LIMIT ?", "DELETE messages"},
		{"SELECT CONCAT_WS('|', 'lock', name) FROM global_locks ORDER BY name", "SELECT global_locks"},
		{"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?", "SELECT information_schema.tables"},
		{"SELECT id, finished_at FROM jobs WHERE finished_at >= ? AND finished_at < ? AND EXISTS (SELECT 1 FROM job_logs l WHERE l.job_id = jobs.id) ORDER BY finished_at, id LIMIT ?", "SELECT jobs"},
		{"SELECT GET_LOCK('naas_tenant_migrate', 60)", "SELECT"},
		{"SELECT RELEASE_LOCK(?)", "SELECT"},
		{"UPDATE messages SET status = 'sent', data = NULL, last_error = NULL WHERE id = ? AND attempts = ? AND status = 'queued'", "UPDATE messages"},
		{"SELECT status, COUNT(*) FROM instances GROUP BY status", "SELECT instances"},
		{"CREATE TABLE IF NOT EXISTS schema_migrations (version INT PRIMARY KEY)", "CREATE"},
		{"ALTER TABLE instances ADD COLUMN mcp_enabled BOOLEAN NOT NULL DEFAULT FALSE", "ALTER"},
		// 書き方の違い
		{"\n  insert into t values (?)", "INSERT t"},
		{"INSERT LOW_PRIORITY IGNORE t (a) VALUES (1)", "INSERT t"},
		{"REPLACE INTO kv (k, v) VALUES (?, ?)", "REPLACE kv"},
		{"UPDATE LOW_PRIORITY IGNORE users SET a = 1", "UPDATE users"},
		{"update `users` set a = 1", "UPDATE users"},
		{"(SELECT a FROM t1 WHERE x = 1)", "SELECT t1"},
		{"SELECT a FROM t1 UNION SELECT b FROM t2", "SELECT t1"},
		{"select a from `my_db`.`orders` o", "SELECT my_db.orders"},
		{"/* 前置きのコメント */ SELECT 1 FROM users", "SELECT users"},
		{"-- 1 行のコメント\nDELETE FROM sessions WHERE id = ?", "DELETE sessions"},
		{"# コメント\nUPDATE t SET a = 1", "UPDATE t"},
		{"SELECT a, b\nFROM\n\tusers\tWHERE id = ?", "SELECT users"},
		// 引用符とコメントの中の FROM は読まない
		{"SELECT 'x FROM secrets' AS a, \"FROM evil\" FROM users", "SELECT users"},
		{"SELECT 'it''s FROM x', 'a\\' FROM y' FROM users", "SELECT users"},
		{"SELECT a /* FROM hidden */ FROM users", "SELECT users"},
		{"SELECT a -- FROM hidden\nFROM users", "SELECT users"},
		{"SELECT a # FROM hidden\nFROM users", "SELECT users"},
		{"SELECT a--1 FROM users", "SELECT users"},
		{"SELECT `from` FROM users", "SELECT users"},
		{"SELECT EXTRACT(YEAR FROM created_at), TRIM(LEADING 'x' FROM name) FROM users", "SELECT users"},
		// 誤りそうなら表を付けない
		{"SELECT * FROM (SELECT id FROM jobs) j JOIN users u ON u.id = j.id", "SELECT"},
		{"SELECT 1 FROM DUAL", "SELECT"},
		{"SELECT 1", "SELECT"},
		{"SELECT * FROM JSON_TABLE(?, '$[*]' COLUMNS (a INT PATH '$')) jt", "SELECT"},
		{"SELECT * FROM my_func(1)", "SELECT"},
		{"(SELECT 1) UNION (SELECT a FROM t)", "SELECT"},
		{"SELECT 1 UNION SELECT a FROM t", "SELECT"},
		{"SELECT a FROM 'users'", "SELECT"},
		{"SELECT a FROM \"users\"", "SELECT"},
		{"SELECT a FROM `bad name`", "SELECT"},
		{"SELECT a FROM `x``y`", "SELECT"},
		{"SELECT a FROM 12345", "SELECT"},
		// 数字で始まる字句（数の値）は表にしない
		{"SELECT a FROM 0x41424344", "SELECT"},
		{"SELECT a FROM 0X41424344", "SELECT"},
		{"SELECT a FROM 0b1010", "SELECT"},
		{"SELECT a FROM 1e5", "SELECT"},
		{"SELECT a FROM 1E5 WHERE x = 1", "SELECT"},
		{"SELECT a FROM 9abc", "SELECT"},
		{"SELECT a FROM `0x41`", "SELECT"},
		{"SELECT a FROM db.0x41", "SELECT"},
		{"DELETE FROM 0x41 WHERE id = 1", "DELETE"},
		{"INSERT INTO 1e5 VALUES (1)", "INSERT"},
		{"UPDATE 0b11 SET a = 1", "UPDATE"},
		{"SELECT a FROM t0x41", "SELECT t0x41"},
		{"SELECT a FROM t" + strings.Repeat("x", 64), "SELECT"},
		{"SELECT a FROM `表`", "SELECT"},
		{"SELECT a FROM ?", "SELECT"},
		{"SELECT 'unterminated FROM users", "SELECT"},
		{"SELECT /* unterminated FROM users", "SELECT"},
		{"SELECT a FROM db.", "SELECT"},
		{"WITH x AS (SELECT 1) SELECT * FROM x", "WITH"},
		{"CALL secret_proc('x')", "OTHER"},
		{"", "OTHER"},
		{"   ", "OTHER"},
		{"'SELECT'", "OTHER"},
		{"(((", "OTHER"},
		{"START TRANSACTION", "OTHER"},
	} {
		if got := parseSQL(tc.sql).spanName(); got != tc.want {
			t.Errorf("parseSQL(%q) = %q, want %q", tc.sql, got, tc.want)
		}
	}
}

// 名前に入るのは決めた操作と識別子の形の表だけ（値や ID は入らない）。
func FuzzParseSQL(f *testing.F) {
	for _, s := range []string{"SELECT a FROM t WHERE x = 'v'", "INSERT INTO `a`.`b` (x) VALUES (?)", "UPDATE t SET a = 1", "(SELECT 1) UNION SELECT 2"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		info := parseSQL(s)
		known := info.op == "OTHER"
		for _, o := range sqlOps {
			known = known || info.op == o
		}
		if !known {
			t.Fatalf("知らない操作 %q", info.op)
		}
		if info.table != "" {
			if len(info.table) > 129 {
				t.Fatalf("表が長い %q", info.table)
			}
			for _, part := range strings.Split(info.table, ".") {
				if _, ok := identPart(sqlTok{kind: tokQuoted, text: part}); !ok {
					t.Fatalf("表が識別子の形でない %q", info.table)
				}
			}
		}
	})
}

// dbSpans は DB の span だけを取り出す。
func dbSpans(spans tracetest.SpanStubs) tracetest.SpanStubs {
	var out tracetest.SpanStubs
	for _, s := range spans {
		if attr(s.Attributes, "db.system.name") == "mysql" {
			out = append(out, s)
		}
	}
	return out
}

func spanNamed(t *testing.T, spans tracetest.SpanStubs, name string) tracetest.SpanStub {
	t.Helper()
	for _, s := range spans {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("span %q がない", name)
	return tracetest.SpanStub{}
}

// ctx に記録中の span が無いとき（要求の外、Untraced、claim のポーリングなど）は DB の span を作らない。
// このパッケージの外で作った span（dbBudget を持たない）の下にも作らない。
func TestDBSpanNeedsParent(t *testing.T) {
	m := setupInMemory(t)
	db := sql.OpenDB(WrapConnector(&fakeConnector{skip: true}))
	defer db.Close()

	ctxs := map[string]context.Context{
		"background": context.Background(),
		"untraced":   Untraced(context.Background()),
	}
	_, parent := StartRoot(context.Background(), "root")
	ctxs["untraced の子"] = Untraced(trace.ContextWithSpan(context.Background(), parent))
	foreignCtx, foreign := m.tel.st.tracer.Start(context.Background(), "foreign")
	ctxs["外で作った span"] = foreignCtx
	ended, endedSpan := StartRoot(context.Background(), "ended")
	End(endedSpan, nil)
	ctxs["閉じた span"] = ended
	// StartSpan に親が無いときは span を作らないので、その下にも作らない
	noParent, _ := StartSpan(context.Background(), "child")
	ctxs["親の無い StartSpan"] = noParent

	for name, ctx := range ctxs {
		if _, err := db.ExecContext(ctx, "UPDATE jobs SET a = ? WHERE id = ?", 1, 2); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs").Scan(&n); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	End(parent, nil)
	foreign.End()
	if got := dbSpans(m.flush(t)); len(got) != 0 {
		t.Errorf("親の無い問い合わせに span を作った: %d 個（最初 %q）", len(got), got[0].Name)
	}
}

// 親の span 1 つにつき DB の span は 200 個まで。超えた分は作らず、親の db.spans_dropped に数を残す。
// 数えるのは span ごと（子の span の下には、親とは別に 200 個まで作る）。
func TestDBSpanLimitPerParent(t *testing.T) {
	m := setupInMemory(t)
	db := sql.OpenDB(WrapConnector(&fakeConnector{}))
	defer db.Close()
	db.SetMaxOpenConns(1)

	ctx, root := StartRoot(context.Background(), "root")
	for range maxDBSpansPerParent + 50 {
		if _, err := db.ExecContext(ctx, "UPDATE jobs SET a = 1"); err != nil {
			t.Fatal(err)
		}
	}
	childCtx, child := StartSpan(ctx, "child")
	for range 10 {
		if _, err := db.ExecContext(childCtx, "UPDATE jobs SET a = 1"); err != nil {
			t.Fatal(err)
		}
	}
	End(child, nil)
	End(root, nil)

	spans := m.flush(t)
	rootStub, childStub := spanNamed(t, spans, "root"), spanNamed(t, spans, "child")
	underRoot, underChild := 0, 0
	for _, s := range dbSpans(spans) {
		switch s.Parent.SpanID() {
		case rootStub.SpanContext.SpanID():
			underRoot++
		case childStub.SpanContext.SpanID():
			underChild++
		}
	}
	// 根の下：db.connect 1 個と UPDATE 199 個で 200 個。残りの 51 個は作らない
	if underRoot != maxDBSpansPerParent || underChild != 10 {
		t.Errorf("根の下 %d 個、子の下 %d 個", underRoot, underChild)
	}
	if got := attr(rootStub.Attributes, "db.spans_dropped"); got != "51" {
		t.Errorf("db.spans_dropped = %q", got)
	}
	if got := attr(childStub.Attributes, "db.spans_dropped"); got != "" {
		t.Errorf("子の db.spans_dropped = %q", got)
	}
}

// 並行に問い合わせても、作る span は 200 個ちょうどで、作った数と db.spans_dropped の和が問い合わせの数になる。
func TestDBSpanLimitConcurrent(t *testing.T) {
	m := setupInMemory(t)
	db := sql.OpenDB(WrapConnector(&fakeConnector{}))
	defer db.Close()
	const conns, workers, each = 4, 8, 40
	db.SetMaxOpenConns(conns)
	db.SetMaxIdleConns(conns)
	// 接続を先に張っておく（親の無い ctx なので db.connect は作らない）
	var held []*sql.Conn
	for range conns {
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	for _, c := range held {
		_ = c.Close()
	}

	ctx, root := StartRoot(context.Background(), "root")
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				if _, err := db.ExecContext(ctx, "UPDATE jobs SET a = 1"); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	End(root, nil)

	spans := m.flush(t)
	created := len(dbSpans(spans))
	if created != maxDBSpansPerParent {
		t.Errorf("作った DB の span %d 個", created)
	}
	if got, want := attr(spanNamed(t, spans, "root").Attributes, "db.spans_dropped"), strconv.Itoa(workers*each-maxDBSpansPerParent); got != want {
		t.Errorf("db.spans_dropped = %q, want %q", got, want)
	}
}

// トランザクションは db.tx の span にし、中の問い合わせをその子にする。Commit と Rollback を属性に残す。
// トランザクションの中でも、別の span の ctx で流した問い合わせは、その span の子にする。
func TestDBTransactionSpan(t *testing.T) {
	m := setupInMemory(t)
	db := sql.OpenDB(WrapConnector(&fakeConnector{skip: true}))
	defer db.Close()
	db.SetMaxOpenConns(1)

	ctx, root := StartRoot(context.Background(), "root")
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "SELECT id FROM jobs WHERE id = ? FOR UPDATE", "J1"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE jobs SET status = 'running' WHERE id = ?", "J1"); err != nil {
		t.Fatal(err)
	}
	innerCtx, inner := StartSpan(ctx, "hash")
	if _, err := tx.ExecContext(innerCtx, "INSERT INTO job_logs (job_id) VALUES (?)", "J1"); err != nil {
		t.Fatal(err)
	}
	End(inner, nil)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// トランザクションのあとの問い合わせは根の子
	if _, err := db.ExecContext(ctx, "DELETE FROM job_logs WHERE job_id = ?", "J1"); err != nil {
		t.Fatal(err)
	}
	tx2, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatal(err)
	}
	End(root, nil)

	spans := m.flush(t)
	rootID := spanNamed(t, spans, "root").SpanContext.SpanID()
	var txs []tracetest.SpanStub
	for _, s := range spans {
		if s.Name == "db.tx" {
			txs = append(txs, s)
		}
	}
	if len(txs) != 2 {
		t.Fatalf("db.tx の数 %d", len(txs))
	}
	tx1 := txs[0]
	if tx1.SpanKind != trace.SpanKindInternal || tx1.Parent.SpanID() != rootID ||
		attr(tx1.Attributes, "db.transaction.outcome") != "commit" || attr(txs[1].Attributes, "db.transaction.outcome") != "rollback" {
		t.Errorf("db.tx: %v %v / %v", tx1.SpanKind, tx1.Attributes, txs[1].Attributes)
	}
	for name, parent := range map[string]trace.SpanID{
		"SELECT jobs":     tx1.SpanContext.SpanID(),
		"UPDATE jobs":     tx1.SpanContext.SpanID(),
		"INSERT job_logs": spanNamed(t, spans, "hash").SpanContext.SpanID(),
		"DELETE job_logs": rootID,
	} {
		s := spanNamed(t, spans, name)
		if s.Parent.SpanID() != parent || s.SpanKind != trace.SpanKindClient {
			t.Errorf("%q の親 %v（種類 %v）, want %v", name, s.Parent.SpanID(), s.SpanKind, parent)
		}
		if s.StartTime.Before(tx1.StartTime) {
			t.Errorf("%q が db.tx より前に始まっている", name)
		}
	}
	for _, name := range []string{"SELECT jobs", "UPDATE jobs"} {
		if s := spanNamed(t, spans, name); s.EndTime.After(tx1.EndTime) {
			t.Errorf("%q が db.tx より後に終わっている", name)
		}
	}
}

// BeginTx が失敗したときも db.tx を閉じ、エラーの種類を残す。
// bad_conn（database/sql が別の接続でやり直す）のときは span を作らず、親の db.error のイベントだけにする。
func TestDBTransactionErrors(t *testing.T) {
	m := setupInMemory(t)
	ctx, root := StartRoot(context.Background(), "root")
	lockErr := &dbConn{next: &errTxConn{err: errors.New("Error 1205 (HY000): Lock wait timeout exceeded; " + secretEmail)}}
	if _, err := lockErr.BeginTx(ctx, beginOpts); err == nil {
		t.Fatal("BeginTx が失敗しない")
	}
	if lockErr.tx.Load() != nil {
		t.Error("失敗した BeginTx のトランザクションが残っている")
	}
	bad := &dbConn{next: &errTxConn{err: driver.ErrBadConn}}
	if _, err := bad.BeginTx(ctx, beginOpts); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("BeginTx: %v", err)
	}
	End(root, nil)
	spans := m.flush(t)
	var txs tracetest.SpanStubs
	for _, s := range spans {
		if s.Name == "db.tx" {
			txs = append(txs, s)
		}
	}
	if len(txs) != 1 {
		t.Fatalf("db.tx の数 %d", len(txs))
	}
	if s := txs[0]; s.Status.Code.String() != "Error" || attr(s.Attributes, "error.type") != "mysql_1205" || s.EndTime.IsZero() {
		t.Errorf("db.tx: %v %v", s.Status, s.Attributes)
	}
	evs := spanNamed(t, spans, "root").Events
	if len(evs) != 1 || evs[0].Name != "db.error" || attr(evs[0].Attributes, "error.type") != "bad_conn" ||
		attr(evs[0].Attributes, "db.operation.name") != "BEGIN" {
		t.Errorf("根のイベント: %+v", evs)
	}
}

// errTxConn は BeginTx を持たず、Begin が err で失敗する接続。
type errTxConn struct {
	fakeConn
	err error
}

var beginOpts = driver.TxOptions{}

func (c *errTxConn) Begin() (driver.Tx, error) { return nil, c.err }

// ErrBadConn で database/sql がやり直したときは、失敗した span を残さない（やり直して成功した span 1 つだけ）。
// 失敗は親の db.error のイベント（error.type=bad_conn）にだけ残す。
func TestDBBadConnRetryLeavesNoFailedSpan(t *testing.T) {
	for _, skip := range []bool{false, true} { // 直接の実行と、Prepare → 実行の道
		m := setupInMemory(t)
		fake := &fakeConnector{skip: skip}
		db := sql.OpenDB(WrapConnector(fake))
		ctx, root := StartRoot(context.Background(), "root")
		fake.badConn.Store(1)
		if _, err := db.ExecContext(ctx, "UPDATE jobs SET a = ?", 1); err != nil {
			t.Fatal(err)
		}
		fake.badConn.Store(1)
		var n int
		if err := db.QueryRowContext(ctx, "SELECT n FROM jobs WHERE id = ?", 1).Scan(&n); err != nil {
			t.Fatal(err)
		}
		End(root, nil)
		db.Close()
		spans := m.flush(t)
		count := map[string]int{}
		for _, s := range dbSpans(spans) {
			count[s.Name]++
			if s.Status.Code.String() == "Error" || attr(s.Attributes, "error.type") != "" {
				t.Errorf("skip=%v: 失敗した span が残った: %q %v", skip, s.Name, s.Attributes)
			}
		}
		if count["UPDATE jobs"] != 1 || count["SELECT jobs"] != 1 {
			t.Errorf("skip=%v: span の数 %v", skip, count)
		}
		bad := 0
		for _, ev := range spanNamed(t, spans, "root").Events {
			if ev.Name == "db.error" && attr(ev.Attributes, "error.type") == "bad_conn" {
				bad++
			}
		}
		if bad != 2 {
			t.Errorf("skip=%v: bad_conn のイベント %d 個", skip, bad)
		}
	}
}

// Query の span は、結果の行を読み終えるか Close するまでを含み、読んだ行の数を db.response.returned_rows に付ける。
func TestDBQuerySpanCoversReadingRows(t *testing.T) {
	m := setupInMemory(t)
	fake := &fakeConnector{rows: 5, rowDelay: 10 * time.Millisecond}
	db := sql.OpenDB(WrapConnector(fake))
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, root := StartRoot(context.Background(), "root")

	// 1. 最後まで読む
	rows, err := db.QueryContext(ctx, "SELECT id FROM jobs")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil || n != 5 {
		t.Fatalf("%d 行: %v", n, err)
	}
	_ = rows.Close()
	// 2. QueryRow（1 行読んで Scan が閉じる）
	var v int
	if err := db.QueryRowContext(ctx, "SELECT id FROM instances").Scan(&v); err != nil {
		t.Fatal(err)
	}
	// 3. 途中まで読んで Close
	rows, err = db.QueryContext(ctx, "SELECT id FROM users")
	if err != nil {
		t.Fatal(err)
	}
	rows.Next()
	rows.Next()
	_ = rows.Close()
	// 4. 途中まで読んで、Close を呼ばずに ctx を取り消す（database/sql が Close する）
	cctx, cancel := context.WithCancel(ctx)
	rows, err = db.QueryContext(cctx, "SELECT id FROM messages")
	if err != nil {
		t.Fatal(err)
	}
	rows.Next()
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for !hasSpan(m.flush(t), "SELECT messages") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	End(root, nil)

	spans := m.flush(t)
	for name, want := range map[string]struct {
		rows string
		min  time.Duration
	}{
		"SELECT jobs":      {"5", 50 * time.Millisecond},
		"SELECT instances": {"1", 10 * time.Millisecond},
		"SELECT users":     {"2", 20 * time.Millisecond},
		"SELECT messages":  {"1", 10 * time.Millisecond},
	} {
		s := spanNamed(t, spans, name)
		if got := attr(s.Attributes, "db.response.returned_rows"); got != want.rows {
			t.Errorf("%q の db.response.returned_rows = %q, want %q", name, got, want.rows)
		}
		if d := s.EndTime.Sub(s.StartTime); d < want.min {
			t.Errorf("%q の時間 %v が行を読む時間（%v 以上）を含まない", name, d, want.min)
		}
		if s.Status.Code.String() == "Error" {
			t.Errorf("%q: %v", name, s.Status)
		}
	}
}

func hasSpan(spans tracetest.SpanStubs, name string) bool {
	for _, s := range spans {
		if s.Name == name {
			return true
		}
	}
	return false
}

// Close を呼ばなくても、最後の行を読んだところ（io.EOF）か、読み取りの失敗で span を閉じる。
// Close も読み終わりも無いまま捨てた Rows の span は、送らず、SDK にも残らない（GC で回収される）。
func TestDBRowsWithoutClose(t *testing.T) {
	m := setupInMemory(t)
	conn := &dbConn{next: &fakeConn{c: &fakeConnector{rows: 2}}}
	ctx, root := StartRoot(context.Background(), "root")
	dest := make([]driver.Value, 1)

	rows, err := conn.QueryContext(ctx, "SELECT a FROM read_to_end", nil)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next(dest) == nil {
	}
	failing := wrapRows(&errNextRows{}, conn.querySpan(ctx, "SELECT b FROM read_fails", time.Now()))
	if err := failing.Next(dest); err == nil {
		t.Fatal("Next が失敗しない")
	}

	collected := make(chan struct{}, 1)
	func() {
		rows, err := conn.QueryContext(ctx, "SELECT c FROM abandoned", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = rows.Next(dest)
		runtime.SetFinalizer(rows.(*dbRows).span, func(any) { collected <- struct{}{} })
	}()
	gone := false
	for i := 0; i < 50 && !gone; i++ {
		runtime.GC()
		select {
		case <-collected:
			gone = true
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !gone {
		t.Error("捨てた Rows の span が回収されない")
	}
	End(root, nil)

	spans := m.flush(t)
	if s := spanNamed(t, spans, "SELECT read_to_end"); attr(s.Attributes, "db.response.returned_rows") != "2" || s.Status.Code.String() == "Error" {
		t.Errorf("読み終えた span: %v %v", s.Status, s.Attributes)
	}
	if s := spanNamed(t, spans, "SELECT read_fails"); attr(s.Attributes, "error.type") != "mysql_2013" ||
		s.Status.Code.String() != "Error" || attr(s.Attributes, "db.response.returned_rows") != "0" {
		t.Errorf("読み取りに失敗した span: %v %v", s.Status, s.Attributes)
	}
	if hasSpan(spans, "SELECT abandoned") {
		t.Error("閉じていない span が送られた")
	}
}

type errNextRows struct{ fakeRows }

func (*errNextRows) Next([]driver.Value) error {
	return errors.New("Error 2013 (HY000): Lost connection to MySQL server during query")
}

// 包んだ Rows は、元の Rows が持つ拡張のインターフェースだけを持ち、呼び出しをそのまま中継する。
func TestRowsWrappersExposeOnlyWhatTheDriverHas(t *testing.T) {
	ifaces := []reflect.Type{ // rowsExtMask のビットの順
		reflect.TypeFor[driver.RowsNextResultSet](),
		reflect.TypeFor[driver.RowsColumnTypeDatabaseTypeName](),
		reflect.TypeFor[driver.RowsColumnTypeLength](),
		reflect.TypeFor[driver.RowsColumnTypeNullable](),
		reflect.TypeFor[driver.RowsColumnTypePrecisionScale](),
		reflect.TypeFor[driver.RowsColumnTypeScanType](),
	}
	for m := range len(rowsWrappers) {
		w := rowsWrappers[m](&dbRows{next: &allRows{}, span: noopSpan})
		for i, it := range ifaces {
			if got, want := reflect.TypeOf(w).Implements(it), m&(1<<i) != 0; got != want {
				t.Errorf("mask %d: %v を持つ = %v, want %v", m, it, got, want)
			}
		}
	}
	for _, tc := range []struct {
		name string
		rows driver.Rows
		want int
	}{{"拡張なし", &fakeRows{}, 0}, {"Nullable と ScanType", &nullScanRows{}, 8 | 32}, {"全部", &allRows{}, 63}} {
		w := wrapRows(tc.rows, noopSpan)
		for i, it := range ifaces {
			if got, want := reflect.TypeOf(w).Implements(it), tc.want&(1<<i) != 0; got != want {
				t.Errorf("%s: %v を持つ = %v, want %v", tc.name, it, got, want)
			}
		}
	}

	w := wrapRows(&allRows{}, noopSpan)
	if w.(driver.RowsColumnTypeDatabaseTypeName).ColumnTypeDatabaseTypeName(0) != "VARCHAR" {
		t.Error("DatabaseTypeName")
	}
	if l, ok := w.(driver.RowsColumnTypeLength).ColumnTypeLength(0); l != 42 || !ok {
		t.Error("Length")
	}
	if n, ok := w.(driver.RowsColumnTypeNullable).ColumnTypeNullable(0); !n || !ok {
		t.Error("Nullable")
	}
	if p, s, ok := w.(driver.RowsColumnTypePrecisionScale).ColumnTypePrecisionScale(0); p != 10 || s != 2 || !ok {
		t.Error("PrecisionScale")
	}
	if w.(driver.RowsColumnTypeScanType).ColumnTypeScanType(0) != reflect.TypeFor[string]() {
		t.Error("ScanType")
	}
	nrs := w.(driver.RowsNextResultSet)
	if !nrs.HasNextResultSet() || nrs.NextResultSet() != errNextSet {
		t.Error("NextResultSet")
	}
	// 続きの結果があるときは、1 つ目の結果の終わり（io.EOF）では閉じず、Close で閉じる
	if err := w.Next(make([]driver.Value, 1)); err != io.EOF {
		t.Fatalf("Next: %v", err)
	}
	inner := w.(*dbRows63).dbRows
	if inner.ended.Load() {
		t.Error("続きの結果があるのに閉じた")
	}
	_ = w.Close()
	if !inner.ended.Load() {
		t.Error("Close で閉じない")
	}

	// database/sql の ColumnTypes も中継した値を使う
	m := setupInMemory(t)
	ctx, root := StartRoot(context.Background(), "root")
	db2 := sql.OpenDB(WrapConnector(&rowsConnector{}))
	defer db2.Close()
	rows, err := db2.QueryContext(ctx, "SELECT name FROM users")
	if err != nil {
		t.Fatal(err)
	}
	cts, err := rows.ColumnTypes()
	if err != nil || cts[0].DatabaseTypeName() != "VARCHAR" || cts[0].ScanType() != reflect.TypeFor[string]() {
		t.Errorf("ColumnTypes: %v %v", cts, err)
	}
	if l, ok := cts[0].Length(); l != 42 || !ok {
		t.Errorf("Length: %d %v", l, ok)
	}
	_ = rows.Close()
	End(root, nil)
	if !hasSpan(m.flush(t), "SELECT users") {
		t.Error("span がない")
	}
}

var errNextSet = errors.New("next result set")

// allRows は 1 行も返さず、拡張のインターフェースをすべて持つ。
type allRows struct{ fakeRows }

func (*allRows) HasNextResultSet() bool                            { return true }
func (*allRows) NextResultSet() error                              { return errNextSet }
func (*allRows) ColumnTypeDatabaseTypeName(int) string             { return "VARCHAR" }
func (*allRows) ColumnTypeLength(int) (int64, bool)                { return 42, true }
func (*allRows) ColumnTypeNullable(int) (bool, bool)               { return true, true }
func (*allRows) ColumnTypePrecisionScale(int) (int64, int64, bool) { return 10, 2, true }
func (*allRows) ColumnTypeScanType(int) reflect.Type               { return reflect.TypeFor[string]() }

// nullScanRows は Nullable と ScanType だけを持つ。
type nullScanRows struct{ fakeRows }

func (*nullScanRows) ColumnTypeNullable(int) (bool, bool) { return false, true }
func (*nullScanRows) ColumnTypeScanType(int) reflect.Type { return reflect.TypeFor[int64]() }

// rowsConnector は Query で allRows を返すドライバー。
type rowsConnector struct{}

func (*rowsConnector) Connect(context.Context) (driver.Conn, error) { return &rowsConn{}, nil }
func (*rowsConnector) Driver() driver.Driver                        { return nil }

type rowsConn struct{ fakeConn }

func (*rowsConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &allRows{}, nil
}

// 引数つきの問い合わせ（ドライバーが ErrSkip を返し、database/sql が Prepare → 実行で流し直す）は span 1 つ。
// Prepare の時間はその span に入れる。準備しておいた文を実行するときは、実行のたびに span を作る（Prepare は span にしない）。
// Prepare が失敗したら、その問い合わせの span をエラーにする。
func TestDBPreparedStatements(t *testing.T) {
	m := setupInMemory(t)
	fake := &fakeConnector{skip: true, prepareDelay: 20 * time.Millisecond}
	db := sql.OpenDB(WrapConnector(fake))
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := db.PingContext(context.Background()); err != nil { // 接続を先に張っておく
		t.Fatal(err)
	}

	// 要求の外（起動のとき）に準備した文
	stmt, err := db.PrepareContext(context.Background(), "SELECT status FROM jobs WHERE id = ?")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()

	ctx, root := StartRoot(context.Background(), "root")
	if _, err := db.ExecContext(ctx, "UPDATE instances SET note = ? WHERE id = ?", "x", "demo"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		var n int
		if err := stmt.QueryRowContext(ctx, "J1").Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	fake.prepareDelay = 0
	fake.prepareErr = errors.New("Error 1146 (42S02): Table 'naas.no_such' doesn't exist")
	if _, err := db.ExecContext(ctx, "SELECT * FROM no_such WHERE id = ?", 1); err == nil {
		t.Fatal("エラーにならない")
	}
	End(root, nil)

	spans := dbSpans(m.flush(t))
	var names []string
	for _, s := range spans {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "UPDATE instances,SELECT jobs,SELECT jobs,SELECT no_such" {
		t.Fatalf("span: %v", names)
	}
	if d := spans[0].EndTime.Sub(spans[0].StartTime); d < 20*time.Millisecond {
		t.Errorf("Prepare の時間が入っていない: %v", d)
	}
	for _, s := range spans[1:3] {
		if d := s.EndTime.Sub(s.StartTime); d >= 20*time.Millisecond {
			t.Errorf("要求の外の Prepare の時間が入っている: %v", d)
		}
	}
	if s := spans[3]; s.Status.Code.String() != "Error" || attr(s.Attributes, "error.type") != "mysql_1146" {
		t.Errorf("Prepare の失敗: %v %v", s.Status, s.Attributes)
	}
}

// 新しい接続を張るときは db.connect の span にする（親があるときだけ）。失敗したらエラーの種類を残す。
func TestDBConnectSpan(t *testing.T) {
	m := setupInMemory(t)
	fake := &fakeConnector{connectErr: errors.New("Error 1045 (28000): Access denied for user 'naas'@'" + secretIP + "'")}
	db := sql.OpenDB(WrapConnectorNamespace(fake, "naas"))
	defer db.Close()
	ctx, root := StartRoot(context.Background(), "root")
	if err := db.PingContext(ctx); err == nil {
		t.Fatal("接続が失敗しない")
	}
	fake.connectErr = nil
	if err := db.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(ctx); err != nil { // 張った接続を使い回す：span を作らない
		t.Fatal(err)
	}
	End(root, nil)
	var connects tracetest.SpanStubs
	for _, s := range m.flush(t) {
		if s.Name == "db.connect" {
			connects = append(connects, s)
		}
	}
	// database/sql は bad_conn でない失敗をやり直さないので、失敗 1 回と成功 1 回
	if len(connects) != 2 {
		t.Fatalf("db.connect の数 %d", len(connects))
	}
	if s := connects[0]; s.Status.Code.String() != "Error" || attr(s.Attributes, "error.type") != "mysql_1045" ||
		s.SpanKind != trace.SpanKindClient || attr(s.Attributes, "db.namespace") != "naas" || attr(s.Attributes, "peer.service") != "mysql" {
		t.Errorf("失敗した db.connect: %v %v", s.Status, s.Attributes)
	}
	if s := connects[1]; s.Status.Code.String() == "Error" {
		t.Errorf("成功した db.connect: %v", s.Status)
	}
}

// WithSpanAttributes の job.kind と job.id は DB の span にも付く（tail_sampling が構築ジョブと分かるように）。
func TestDBSpanCarriesJobAttributes(t *testing.T) {
	m := setupInMemory(t)
	db := sql.OpenDB(WrapConnector(&fakeConnector{}))
	defer db.Close()
	ctx := WithSpanAttributes(context.Background(), attribute.String("job.kind", "provision"), attribute.String("job.id", "J1"))
	ctx, root := StartRoot(ctx, "job provision")
	if _, err := db.ExecContext(ctx, "UPDATE jobs SET a = 1"); err != nil {
		t.Fatal(err)
	}
	End(root, nil)
	s := spanNamed(t, m.flush(t), "UPDATE jobs")
	if attr(s.Attributes, "job.kind") != "provision" || attr(s.Attributes, "job.id") != "J1" {
		t.Errorf("属性: %v", s.Attributes)
	}
}

// 計装の重さ。ns/op を比べる：包まない、無効（包まない）、有効で親なし、有効で親あり（span を作る）。
// 問い合わせは ErrSkip を返すドライバー（本物の MySQL のドライバーと同じく Prepare → 実行 → Close の道）。
func BenchmarkDBExec(b *testing.B) {
	const q = "UPDATE instances SET status = ?, updated_at = ? WHERE id = ? AND status IN ('queued', 'running')"
	run := func(b *testing.B, db *sql.DB, ctxFor func(i int) context.Context) {
		b.Helper()
		defer db.Close()
		db.SetMaxOpenConns(1)
		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			if _, err := db.ExecContext(ctxFor(i), q, "running", "2026-12-01", "demo"); err != nil {
				b.Fatal(err)
			}
		}
	}
	bg := func(int) context.Context { return context.Background() }

	b.Run("包まない", func(b *testing.B) {
		run(b, sql.OpenDB(&fakeConnector{skip: true}), bg)
	})
	enable := func(b *testing.B) {
		tel, err := setup(context.Background(), Options{ServiceName: "bench"},
			exporters{span: tracetest.NewNoopExporter(), reader: sdkmetric.NewManualReader(), log: &memLogExporter{}})
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	}
	b.Run("有効_親なし", func(b *testing.B) {
		enable(b)
		run(b, sql.OpenDB(WrapConnector(&fakeConnector{skip: true})), bg)
	})
	b.Run("有効_親あり", func(b *testing.B) {
		enable(b)
		var ctx context.Context
		var root trace.Span
		run(b, sql.OpenDB(WrapConnector(&fakeConnector{skip: true})), func(i int) context.Context {
			// 上限（200）に当たらないよう、100 回ごとに親を替える
			if i%100 == 0 {
				if root != nil {
					root.End()
				}
				ctx, root = StartRoot(context.Background(), "root")
			}
			return ctx
		})
		if root != nil {
			root.End()
		}
	})
}

func BenchmarkParseSQL(b *testing.B) {
	q := "SELECT id, netbox_id, owner_id, owner_email, owner_name, status, plugins, previous_plugins, mcp_enabled, " +
		"(SELECT fj.type FROM jobs fj WHERE fj.id = instances.last_failed_job_id) FROM instances WHERE owner_id = ? AND deleted_at IS NULL ORDER BY created_at DESC"
	b.ReportAllocs()
	for range b.N {
		_ = parseSQL(q).spanName()
	}
}
