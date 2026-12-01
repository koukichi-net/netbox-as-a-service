package telemetry

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// slowQuery を超えた問い合わせは、ctx の span のイベントにする（試験で短くする）。
var slowQuery = 500 * time.Millisecond

// maxDBSpansPerParent は、親の span 1 つの下に作る DB の span（問い合わせ、db.tx、db.connect）の上限。
// 超えた分は作らず、親の span の db.spans_dropped に数を残す（1 つのトレースに DB の span が際限なく増えないように）。
const maxDBSpansPerParent = 200

var (
	attrDBSystem  = attribute.String("db.system.name", "mysql")
	attrPeerMySQL = attribute.String("peer.service", "mysql")
)

// WrapConnector は database/sql の接続を包み、問い合わせごとに client span を作る（docs/otel-design.md 3.2）。
//
//   - span を作るのは、ctx にこのパッケージで作った記録中の span（StartSpan、StartClientSpan、StartRoot、
//     HTTPHandler の受け口の span）があるときだけ。親の span 1 つにつき 200 個まで（maxDBSpansPerParent）。
//   - span の名前は「操作 表」（例 SELECT jobs）。属性は db.system.name、db.operation.name、db.collection.name、
//     db.namespace、peer.service だけ。SQL の本文、引数の値、エラーの本文は載せない（エラーは error.type に種類だけ）。
//   - Prepare は span にしない。準備したのと同じ親の下で最初に実行するときは、Prepare の時間をその実行の span に含める
//     （引数つきの問い合わせは database/sql が Prepare → 実行 → Close で流すため、往復 2 回ぶんを 1 つの span にする）。
//     Prepare が失敗したときは、その問い合わせの失敗として span にする。
//   - Query の span は、結果の行を読み終えるか Rows を Close するまで開けておき（行を読む時間も入れる）、
//     読んだ行の数を db.response.returned_rows に付ける。
//   - トランザクションは BeginTx から Commit / Rollback までを db.tx の span にし、中の問い合わせをその子にする。
//   - driver.ErrBadConn（database/sql が別の接続でやり直す）の失敗は span にせず、親のイベント（db.error）だけにする。
//   - 遅い問い合わせ（500ms 超）とエラーは、これまでどおり ctx の span のイベント（db.slow_query、db.error）にもする。
//
// 無効のときは c をそのまま返す（Setup のあとに呼ぶ）。
func WrapConnector(c driver.Connector) driver.Connector { return WrapConnectorNamespace(c, "") }

// WrapConnectorNamespace は WrapConnector と同じだが、DB の span に db.namespace（接続先の DB 名）を付ける。
func WrapConnectorNamespace(c driver.Connector, namespace string) driver.Connector {
	if !Enabled() {
		return c
	}
	return &dbConnector{next: c, namespace: namespace}
}

// dbBudgetKey は、span ごとの DB の span の数（dbBudget）を ctx に載せるキー。
type dbBudgetKey struct{}

// dbBudget は、ある span（owner）の下に作った DB の span の数。owner を作ったときに ctx に載せる。
type dbBudget struct {
	owner trace.SpanID
	span  trace.Span
	used  atomic.Int32

	mu      sync.Mutex // dropped と、それを owner の属性に書く順序を守る（並行に落としても最後の値が最大になるように）
	dropped int64
}

// withDBBudget は、span の下に作る DB の span の数を数えるものを ctx に載せる（記録中の span のときだけ）。
func withDBBudget(ctx context.Context, span trace.Span) context.Context {
	if !span.IsRecording() {
		return ctx
	}
	return context.WithValue(ctx, dbBudgetKey{}, &dbBudget{owner: span.SpanContext().SpanID(), span: span})
}

// take は DB の span を 1 つ作ってよいかを返す。上限を超えたら数えて、owner の db.spans_dropped を更新する。
func (b *dbBudget) take() bool {
	if b.used.Load() < maxDBSpansPerParent && b.used.Add(1) <= maxDBSpansPerParent {
		return true
	}
	b.mu.Lock()
	b.dropped++
	b.span.SetAttributes(attribute.Int64("db.spans_dropped", b.dropped))
	b.mu.Unlock()
	return false
}

// dbSpanParent は、DB の span を作ってよいかを決める。作ってよいときは、計装と、親にする ctx を返す。
// ctx の span が記録中で、このパッケージで作った span（dbBudget の owner）で、上限に達していないときだけ作る。
// tx が開いていて、BeginTx と同じ span の ctx で呼ばれたときは、db.tx を親にする。
func dbSpanParent(ctx context.Context, tx *dbTxState) (*state, context.Context, bool) {
	st := current.Load()
	if st == nil {
		return nil, nil, false
	}
	parent := trace.SpanFromContext(ctx)
	if !parent.IsRecording() {
		return nil, nil, false
	}
	b, _ := ctx.Value(dbBudgetKey{}).(*dbBudget)
	pid := parent.SpanContext().SpanID()
	if b == nil || b.owner != pid || !b.take() {
		return nil, nil, false
	}
	if tx != nil && tx.parent == pid {
		ctx = trace.ContextWithSpan(ctx, tx.span)
	}
	return st, ctx, true
}

// endDBSpan は DB の span を end の時刻で閉じる。エラーは種類だけを載せる（本文には値が入りうる）。
func endDBSpan(span trace.Span, err error, end time.Time) {
	if err != nil {
		span.SetAttributes(attribute.String("error.type", dbErrorType(err)))
		span.SetStatus(codes.Error, "")
	}
	span.End(trace.WithTimestamp(end))
}

type dbConnector struct {
	next      driver.Connector
	namespace string
}

func (c *dbConnector) Connect(ctx context.Context) (driver.Conn, error) {
	start := time.Now()
	conn, err := c.next.Connect(ctx)
	if isBadConn(err) {
		// database/sql が別の接続でやり直すので、span にせず親のイベントだけにする
		observeOp(ctx, "CONNECT", time.Since(start), err)
	} else if st, pctx, ok := dbSpanParent(ctx, nil); ok {
		attrs := []attribute.KeyValue{attrDBSystem, attrPeerMySQL}
		if c.namespace != "" {
			attrs = append(attrs, attribute.String("db.namespace", c.namespace))
		}
		_, span := st.tracer.Start(pctx, "db.connect", trace.WithSpanKind(trace.SpanKindClient),
			trace.WithTimestamp(start), trace.WithAttributes(attrs...))
		endDBSpan(span, err, time.Now())
	}
	if err != nil {
		return nil, err
	}
	return &dbConn{next: conn, namespace: c.namespace}, nil
}

func (c *dbConnector) Driver() driver.Driver { return c.next.Driver() }

func (c *dbConnector) Close() error {
	if cl, ok := c.next.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}

// dbConn は driver.Conn を包む。元の接続が持つ拡張のインターフェースはそのまま中継する。
// database/sql は 1 つの接続を同時に 1 つの呼び出しにしか使わないので、開いているトランザクション（tx）は
// 接続ごとに 1 つ。Rollback は ctx の取り消しで別のゴルーチンから呼ばれうるので atomic にする。
type dbConn struct {
	next      driver.Conn
	namespace string
	tx        atomic.Pointer[dbTxState]
}

// dbTxState は開いているトランザクションの span と、BeginTx を呼んだときの ctx の span。
type dbTxState struct {
	span   trace.Span
	parent trace.SpanID
}

var (
	_ driver.Conn               = (*dbConn)(nil)
	_ driver.ConnBeginTx        = (*dbConn)(nil)
	_ driver.ConnPrepareContext = (*dbConn)(nil)
	_ driver.ExecerContext      = (*dbConn)(nil)
	_ driver.QueryerContext     = (*dbConn)(nil)
	_ driver.Pinger             = (*dbConn)(nil)
	_ driver.SessionResetter    = (*dbConn)(nil)
	_ driver.Validator          = (*dbConn)(nil)
	_ driver.NamedValueChecker  = (*dbConn)(nil)
)

// finishQuery は問い合わせ 1 回の終わりに呼ぶ（Exec と、失敗した Query・Prepare）。遅いときとエラーのときは
// ctx の span にイベントを足し（これまでどおり）、作ってよいときは DB の span を spanStart から今までの時間で作る。
// span は終わってから作る（driver.ErrSkip や driver.ErrBadConn で database/sql が別の道や別の接続でやり直すときに、
// 余計な span を残さないため。ErrBadConn は親のイベントだけにする）。
func (c *dbConn) finishQuery(ctx context.Context, query string, spanStart, start time.Time, err error) {
	if errors.Is(err, driver.ErrSkip) {
		return
	}
	end := time.Now()
	observeQuery(ctx, query, end.Sub(start), err)
	if isBadConn(err) {
		return
	}
	if span := c.querySpan(ctx, query, spanStart); span != nil {
		endDBSpan(span, err, end)
	}
}

// finishRows は Query が返ったときに呼ぶ。成功して span を作ってよいときは、行を読み終えるか Close するまで
// span を開けておく（行を読む時間も DB の時間に入れる）。それ以外は finishQuery と同じ。
func (c *dbConn) finishRows(ctx context.Context, query string, spanStart, start time.Time, rows driver.Rows, err error) driver.Rows {
	if err != nil || rows == nil {
		c.finishQuery(ctx, query, spanStart, start, err)
		return rows
	}
	observeQuery(ctx, query, time.Since(start), nil)
	span := c.querySpan(ctx, query, spanStart)
	if span == nil {
		return rows
	}
	return wrapRows(rows, span)
}

// querySpan は、作ってよいときは問い合わせの span を start の時刻で始めて返す（閉じるのは呼んだ側）。作らないときは nil。
func (c *dbConn) querySpan(ctx context.Context, query string, start time.Time) trace.Span {
	st, pctx, ok := dbSpanParent(ctx, c.tx.Load())
	if !ok {
		return nil
	}
	info := parseSQL(query)
	attrs := make([]attribute.KeyValue, 0, 5)
	attrs = append(attrs, attrDBSystem, attrPeerMySQL, attribute.String("db.operation.name", info.op))
	if info.table != "" {
		attrs = append(attrs, attribute.String("db.collection.name", info.table))
	}
	if c.namespace != "" {
		attrs = append(attrs, attribute.String("db.namespace", c.namespace))
	}
	_, span := st.tracer.Start(pctx, info.spanName(), trace.WithSpanKind(trace.SpanKindClient),
		trace.WithTimestamp(start), trace.WithAttributes(attrs...))
	return span
}

func (c *dbConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *dbConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	start := time.Now()
	var s driver.Stmt
	var err error
	if p, ok := c.next.(driver.ConnPrepareContext); ok {
		s, err = p.PrepareContext(ctx, query)
	} else {
		s, err = c.next.Prepare(query)
	}
	if err != nil {
		// 表が無い、構文の誤りなどは Prepare で返る。その問い合わせの失敗として span にする
		c.finishQuery(ctx, query, start, start, err)
		return nil, err
	}
	observeQuery(ctx, query, time.Since(start), nil)
	ds := &dbStmt{next: s, conn: c, query: query, prepStart: start}
	if sp := trace.SpanFromContext(ctx); sp.IsRecording() {
		ds.prepParent = sp.SpanContext().SpanID()
	}
	return ds, nil
}

func (c *dbConn) Close() error { return c.next.Close() }

// Begin は driver.Conn が求めるため（database/sql は BeginTx を使う）。
func (c *dbConn) Begin() (driver.Tx, error) { return c.next.Begin() } //nolint:staticcheck

// BeginTx は、作ってよいときは db.tx の span を BeginTx を呼んだ時刻から始める（Commit か Rollback で閉じる）。
// span は BeginTx が返ってから作る（ErrBadConn で database/sql が別の接続でやり直すときは、親のイベントだけにする）。
func (c *dbConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	start := time.Now()
	var tx driver.Tx
	var err error
	if b, ok := c.next.(driver.ConnBeginTx); ok {
		tx, err = b.BeginTx(ctx, opts)
	} else {
		tx, err = c.next.Begin() //nolint:staticcheck
	}
	if isBadConn(err) {
		observeOp(ctx, "BEGIN", time.Since(start), err)
		return nil, err
	}
	st, pctx, ok := dbSpanParent(ctx, nil)
	if !ok {
		return tx, err
	}
	attrs := []attribute.KeyValue{attrDBSystem}
	if c.namespace != "" {
		attrs = append(attrs, attribute.String("db.namespace", c.namespace))
	}
	_, span := st.tracer.Start(pctx, "db.tx", trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithTimestamp(start), trace.WithAttributes(attrs...))
	if err != nil {
		endDBSpan(span, err, time.Now())
		return nil, err
	}
	state := &dbTxState{span: span, parent: trace.SpanFromContext(ctx).SpanContext().SpanID()}
	c.tx.Store(state)
	return &dbTx{next: tx, conn: c, state: state}, nil
}

func (c *dbConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.next.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	res, err := e.ExecContext(ctx, query, args)
	c.finishQuery(ctx, query, start, start, err)
	return res, err
}

func (c *dbConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.next.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	rows, err := q.QueryContext(ctx, query, args)
	return c.finishRows(ctx, query, start, start, rows, err), err
}

func (c *dbConn) Ping(ctx context.Context) error {
	if p, ok := c.next.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *dbConn) ResetSession(ctx context.Context) error {
	if r, ok := c.next.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *dbConn) IsValid() bool {
	if v, ok := c.next.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *dbConn) CheckNamedValue(nv *driver.NamedValue) error {
	if n, ok := c.next.(driver.NamedValueChecker); ok {
		return n.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

// dbTx は driver.Tx を包み、Commit か Rollback で db.tx の span を閉じる。
type dbTx struct {
	next  driver.Tx
	conn  *dbConn
	state *dbTxState
}

func (t *dbTx) Commit() error {
	err := t.next.Commit()
	t.end("commit", err)
	return err
}

func (t *dbTx) Rollback() error {
	err := t.next.Rollback()
	t.end("rollback", err)
	return err
}

func (t *dbTx) end(outcome string, err error) {
	t.conn.tx.CompareAndSwap(t.state, nil)
	t.state.span.SetAttributes(attribute.String("db.transaction.outcome", outcome))
	endDBSpan(t.state.span, err, time.Now())
}

// dbStmt は driver.Stmt を包む。
type dbStmt struct {
	next  driver.Stmt
	conn  *dbConn
	query string

	prepStart  time.Time    // Prepare を始めた時刻
	prepParent trace.SpanID // Prepare の ctx の記録中の span（無ければ 0）
	used       atomic.Bool  // 一度でも実行したか
}

var (
	_ driver.Stmt              = (*dbStmt)(nil)
	_ driver.StmtExecContext   = (*dbStmt)(nil)
	_ driver.StmtQueryContext  = (*dbStmt)(nil)
	_ driver.NamedValueChecker = (*dbStmt)(nil)
	_ driver.ColumnConverter   = (*dbStmt)(nil) //nolint:staticcheck
)

// spanStart は、実行の span を始める時刻。Prepare と同じ span の下で最初に実行するときは Prepare の始まりにする。
func (s *dbStmt) spanStart(ctx context.Context, start time.Time) time.Time {
	if s.used.Swap(true) || !s.prepParent.IsValid() || trace.SpanFromContext(ctx).SpanContext().SpanID() != s.prepParent {
		return start
	}
	return s.prepStart
}

func (s *dbStmt) Close() error  { return s.next.Close() }
func (s *dbStmt) NumInput() int { return s.next.NumInput() }

//nolint:staticcheck // driver.Stmt が求めるため
func (s *dbStmt) Exec(args []driver.Value) (driver.Result, error) { return s.next.Exec(args) }

//nolint:staticcheck // driver.Stmt が求めるため
func (s *dbStmt) Query(args []driver.Value) (driver.Rows, error) { return s.next.Query(args) }

func (s *dbStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	start := time.Now()
	var res driver.Result
	var err error
	if e, ok := s.next.(driver.StmtExecContext); ok {
		res, err = e.ExecContext(ctx, args)
	} else {
		var vs []driver.Value
		if vs, err = namedToValues(args); err == nil {
			res, err = s.next.Exec(vs) //nolint:staticcheck
		}
	}
	s.conn.finishQuery(ctx, s.query, s.spanStart(ctx, start), start, err)
	return res, err
}

func (s *dbStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	start := time.Now()
	var rows driver.Rows
	var err error
	if q, ok := s.next.(driver.StmtQueryContext); ok {
		rows, err = q.QueryContext(ctx, args)
	} else {
		var vs []driver.Value
		if vs, err = namedToValues(args); err == nil {
			rows, err = s.next.Query(vs) //nolint:staticcheck
		}
	}
	return s.conn.finishRows(ctx, s.query, s.spanStart(ctx, start), start, rows, err), err
}

func (s *dbStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if n, ok := s.next.(driver.NamedValueChecker); ok {
		return n.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func (s *dbStmt) ColumnConverter(idx int) driver.ValueConverter { //nolint:staticcheck
	if c, ok := s.next.(driver.ColumnConverter); ok { //nolint:staticcheck
		return c.ColumnConverter(idx)
	}
	return driver.DefaultParameterConverter
}

func namedToValues(args []driver.NamedValue) ([]driver.Value, error) {
	vs := make([]driver.Value, len(args))
	for i, a := range args {
		if a.Name != "" {
			return nil, errors.New("telemetry: 名前付きの引数はこのドライバーでは使えません")
		}
		vs[i] = a.Value
	}
	return vs, nil
}

// observeQuery は遅い問い合わせとエラーを ctx の span のイベントにする（DB の span を作ったときも作らないときも）。
// 時間は問い合わせが返るまで（結果の行を読む時間は入れない。行を読む時間は DB の span に入る）。
func observeQuery(ctx context.Context, query string, d time.Duration, err error) {
	if err == nil && d <= slowQuery {
		return
	}
	observeOp(ctx, sqlOperation(query), d, err)
}

// observeOp は observeQuery と同じだが、操作の名前（BEGIN、CONNECT など）を直接渡す。
func observeOp(ctx context.Context, op string, d time.Duration, err error) {
	if err == nil && d <= slowQuery {
		return
	}
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	attrs := []attribute.KeyValue{
		attrDBSystem,
		attribute.String("db.operation.name", op),
		attribute.Int64("db.duration_ms", d.Milliseconds()),
	}
	name := "db.slow_query"
	if err != nil {
		name = "db.error"
		attrs = append(attrs, attribute.String("error.type", dbErrorType(err)))
	}
	span.AddEvent(name, trace.WithAttributes(attrs...))
}

// isBadConn は、database/sql が別の接続でやり直す失敗かどうか（そのときは DB の span を作らない）。
func isBadConn(err error) bool { return err != nil && errors.Is(err, driver.ErrBadConn) }

// dbRows は Query の結果の driver.Rows を包み、行を読み終えたとき（Next が io.EOF で、続きの結果が無い）、
// 読み取りの失敗、Close のどれか最初のときに問い合わせの span を閉じる。読んだ行の数を db.response.returned_rows に付ける。
// database/sql は、行を最後まで読んだとき、ctx が取り消されたとき、Scan（QueryRow）のあとに Close を呼ぶ。
// 呼ばれないまま捨てられた span は終わっていないので送られず、SDK も持ち続けない（終わった span だけが送り口に渡る）。
//
// 元の Rows が持つ拡張のインターフェース（RowsNextResultSet、RowsColumnType*）は、元が持つものだけを持つ型で中継する
// （wrapRows と dbrows.go の rowsWrappers）。
type dbRows struct {
	next  driver.Rows
	span  trace.Span
	rows  atomic.Int64
	ended atomic.Bool
}

// 拡張のインターフェースのうち、driver.Rows を除いたメソッドだけのもの（埋め込んでも Columns などが重ならないように）。
type (
	rowsNextResultSet interface {
		HasNextResultSet() bool
		NextResultSet() error
	}
	rowsDatabaseTypeName interface {
		ColumnTypeDatabaseTypeName(index int) string
	}
	rowsLength interface {
		ColumnTypeLength(index int) (length int64, ok bool)
	}
	rowsNullable interface {
		ColumnTypeNullable(index int) (nullable, ok bool)
	}
	rowsPrecisionScale interface {
		ColumnTypePrecisionScale(index int) (precision, scale int64, ok bool)
	}
	rowsScanType interface {
		ColumnTypeScanType(index int) reflect.Type
	}
)

// rowsExtMask は、r が持つ拡張のインターフェースのビット（rowsWrappers の添え字）。
func rowsExtMask(r driver.Rows) int {
	m := 0
	if _, ok := r.(rowsNextResultSet); ok {
		m |= 1
	}
	if _, ok := r.(rowsDatabaseTypeName); ok {
		m |= 2
	}
	if _, ok := r.(rowsLength); ok {
		m |= 4
	}
	if _, ok := r.(rowsNullable); ok {
		m |= 8
	}
	if _, ok := r.(rowsPrecisionScale); ok {
		m |= 16
	}
	if _, ok := r.(rowsScanType); ok {
		m |= 32
	}
	return m
}

func wrapRows(rows driver.Rows, span trace.Span) driver.Rows {
	r := &dbRows{next: rows, span: span}
	return rowsWrappers[rowsExtMask(rows)](r)
}

func (r *dbRows) Columns() []string { return r.next.Columns() }

func (r *dbRows) Next(dest []driver.Value) error {
	err := r.next.Next(dest)
	switch {
	case err == nil:
		r.rows.Add(1)
	case errors.Is(err, io.EOF):
		// 続きの結果（複数の結果セット）があるときは、まだ閉じない（Close か最後の結果の終わりで閉じる）
		if n, ok := r.next.(rowsNextResultSet); !ok || !n.HasNextResultSet() {
			r.end(nil)
		}
	default:
		r.end(err)
	}
	return err
}

func (r *dbRows) Close() error {
	err := r.next.Close()
	r.end(err)
	return err
}

func (r *dbRows) end(err error) {
	if !r.ended.CompareAndSwap(false, true) {
		return
	}
	r.span.SetAttributes(attribute.Int64("db.response.returned_rows", r.rows.Load()))
	endDBSpan(r.span, err, time.Now())
}

func dbErrorType(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, driver.ErrBadConn):
		return "bad_conn"
	}
	// MySQL のエラー番号（1062 など）だけを載せる。本文には値が入りうる
	if n := mysqlErrorNumber(err.Error()); n != "" {
		return "mysql_" + n
	}
	return "error"
}

// mysqlErrorNumber は "Error 1062 (23000): ..." の形のエラーから番号だけを取り出す。
func mysqlErrorNumber(msg string) string {
	rest, ok := strings.CutPrefix(msg, "Error ")
	if !ok {
		return ""
	}
	end := 0
	for end < len(rest) && end < 5 && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return ""
	}
	return rest[:end]
}
