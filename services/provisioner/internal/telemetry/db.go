package telemetry

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// slowQuery を超えた問い合わせは、ctx の span のイベントにする（試験で短くする）。
var slowQuery = 500 * time.Millisecond

// WrapConnector は database/sql の接続を包み、遅い問い合わせとエラーだけを ctx の span のイベントにする
// （問い合わせごとの span は作らない。docs/otel-design.md 3.2）。イベントには SQL の種類（SELECT など）、
// 時間、エラーの種類だけを載せ、SQL の本文、値、エラーの本文は載せない。
// 無効のときは c をそのまま返す（Setup のあとに呼ぶ）。
func WrapConnector(c driver.Connector) driver.Connector {
	if !Enabled() {
		return c
	}
	return &dbConnector{next: c}
}

type dbConnector struct{ next driver.Connector }

func (c *dbConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.next.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &dbConn{next: conn}, nil
}

func (c *dbConnector) Driver() driver.Driver { return c.next.Driver() }

func (c *dbConnector) Close() error {
	if cl, ok := c.next.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}

// dbConn は driver.Conn を包む。元の接続が持つ拡張のインターフェースはそのまま中継する。
type dbConn struct{ next driver.Conn }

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
	observeQuery(ctx, query, start, err)
	if err != nil {
		return nil, err
	}
	return &dbStmt{next: s, query: query}, nil
}

func (c *dbConn) Close() error { return c.next.Close() }

// Begin は driver.Conn が求めるため（database/sql は BeginTx を使う）。
func (c *dbConn) Begin() (driver.Tx, error) { return c.next.Begin() } //nolint:staticcheck

func (c *dbConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.next.(driver.ConnBeginTx); ok {
		return b.BeginTx(ctx, opts)
	}
	return c.next.Begin() //nolint:staticcheck
}

func (c *dbConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.next.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	res, err := e.ExecContext(ctx, query, args)
	observeQuery(ctx, query, start, err)
	return res, err
}

func (c *dbConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.next.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	rows, err := q.QueryContext(ctx, query, args)
	observeQuery(ctx, query, start, err)
	return rows, err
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

// dbStmt は driver.Stmt を包む。
type dbStmt struct {
	next  driver.Stmt
	query string
}

var (
	_ driver.Stmt              = (*dbStmt)(nil)
	_ driver.StmtExecContext   = (*dbStmt)(nil)
	_ driver.StmtQueryContext  = (*dbStmt)(nil)
	_ driver.NamedValueChecker = (*dbStmt)(nil)
	_ driver.ColumnConverter   = (*dbStmt)(nil) //nolint:staticcheck
)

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
	observeQuery(ctx, s.query, start, err)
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
	observeQuery(ctx, s.query, start, err)
	return rows, err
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

// observeQuery は遅い問い合わせとエラーを ctx の span のイベントにする。
func observeQuery(ctx context.Context, query string, start time.Time, err error) {
	if errors.Is(err, driver.ErrSkip) {
		return
	}
	d := time.Since(start)
	if err == nil && d <= slowQuery {
		return
	}
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	attrs := []attribute.KeyValue{
		attribute.String("db.system.name", "mysql"),
		attribute.String("db.operation.name", sqlOperation(query)),
		attribute.Int64("db.duration_ms", d.Milliseconds()),
	}
	name := "db.slow_query"
	if err != nil {
		name = "db.error"
		attrs = append(attrs, attribute.String("error.type", dbErrorType(err)))
	}
	span.AddEvent(name, trace.WithAttributes(attrs...))
}

// sqlOperation は SQL の最初の語（SELECT など）。知らないものは OTHER にする（本文は載せない）。
func sqlOperation(query string) string {
	q := strings.TrimLeft(query, " \t\r\n(")
	word, _, _ := strings.Cut(q, " ")
	if i := strings.IndexAny(word, "\t\r\n("); i >= 0 {
		word = word[:i]
	}
	switch w := strings.ToUpper(word); w {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "REPLACE", "BEGIN", "COMMIT", "ROLLBACK",
		"CREATE", "ALTER", "DROP", "SET", "SHOW", "WITH", "LOCK", "UNLOCK", "DO":
		return w
	}
	return "OTHER"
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
