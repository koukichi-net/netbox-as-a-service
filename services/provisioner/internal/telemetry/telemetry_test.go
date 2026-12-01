package telemetry

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// collector は OTLP/HTTP の受け口の代わり。受けた本文を信号ごとに貯める（本文は圧縮しない protobuf）。
type collector struct {
	mu     sync.Mutex
	bodies map[string][]byte
	count  int
}

func newCollector(t *testing.T) (*collector, *httptest.Server) {
	c := &collector{bodies: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.bodies[r.URL.Path] = append(c.bodies[r.URL.Path], b...)
		c.count++
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return c, srv
}

func (c *collector) body(path string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.bodies[path])
}

func (c *collector) requests() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

// 試験の中で外へ漏れてはいけない値
const (
	secretEmail = "alice@example.com"
	secretToken = "tok-SECRET-1234567890"
	secretUA    = "UA-should-not-leak/1.0"
	secretIP    = "203.0.113.77"
	secretQuery = "q-SECRET-query"
)

func TestDisabledIsNoop(t *testing.T) {
	coll, srv := newCollector(t)
	t.Setenv(EndpointEnv, "")
	// 信号ごとの送り先があっても、OTEL_EXPORTER_OTLP_ENDPOINT が空なら送らない
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", srv.URL+"/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", srv.URL+"/v1/metrics")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", srv.URL+"/v1/logs")

	before := runtime.NumGoroutine()
	tel, err := Setup(context.Background(), Options{ServiceName: "naas-test"})
	if err != nil {
		t.Fatal(err)
	}
	if Enabled() {
		t.Fatal("エンドポイントが空なのに有効になった")
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("ゴルーチンが増えた: %d -> %d", before, after)
	}

	var gotTraceparent string
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
	}))
	defer down.Close()
	client := &http.Client{Transport: Transport("down", nil)}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		if trace.SpanFromContext(r.Context()).IsRecording() {
			t.Error("無効なのに span がある")
		}
		ctx, span := StartRoot(r.Context(), "job")
		defer End(span, nil)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, down.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
	})
	h := HTTPHandler(mux, mux, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/instances/demo", nil))
	if gotTraceparent != "" {
		t.Errorf("無効なのに traceparent を付けた: %q", gotTraceparent)
	}

	fake := &fakeConnector{}
	if WrapConnector(fake) != driver.Connector(fake) {
		t.Error("無効なのに接続を包んだ")
	}
	var buf bytes.Buffer
	log := slog.New(tel.LogHandler(slog.NewJSONHandler(&buf, nil)))
	log.Warn("警告", "k", "v")
	if !strings.Contains(buf.String(), `"msg":"警告"`) {
		t.Errorf("標準出力のログが出ていない: %s", buf.String())
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := coll.requests(); n != 0 {
		t.Fatalf("無効なのに %d 回送った", n)
	}
}

func TestEndToEndNoForbiddenData(t *testing.T) {
	coll, srv := newCollector(t)
	t.Setenv(EndpointEnv, srv.URL)
	t.Setenv("OTEL_SERVICE_NAME", "naas-test")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment.name=dev,service.namespace=naas")

	var stdout bytes.Buffer
	base := slog.NewJSONHandler(&stdout, nil)
	tel, err := Setup(context.Background(), Options{ServiceName: "fallback", Logger: slog.New(base)})
	if err != nil {
		t.Fatal(err)
	}
	if !Enabled() {
		t.Fatal("有効にならない")
	}
	defer tel.Shutdown(context.Background())
	log := slog.New(tel.LogHandler(base))

	var mu sync.Mutex
	parents := map[string]string{}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		parents[r.URL.Path] = r.Header.Get("traceparent")
		mu.Unlock()
	}))
	defer down.Close()
	client := &http.Client{Transport: Transport("down", nil)}
	call := func(r *http.Request, path string) {
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, down.URL+path+"?email="+secretEmail+"&token="+secretToken, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { call(r, "/from-health") })
	mux.HandleFunc("GET /v1/instances/{id}/status", func(w http.ResponseWriter, r *http.Request) { call(r, "/from-poll") })
	mux.HandleFunc("POST /v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		call(r, "/from-op")
		log.InfoContext(r.Context(), "INFO は送らない", "detail", "info-only-marker")
		log.WarnContext(r.Context(), "警告 "+secretEmail+" http://x.example/p?"+secretQuery,
			"email", secretEmail, "remote", secretIP, "instance_id", r.PathValue("id"), "err", errors.New("failed for "+secretEmail))
		w.WriteHeader(http.StatusInternalServerError)
	})
	h := HTTPHandler(mux, mux, SkipPatterns("GET /healthz", "GET /v1/instances/{id}/status"))
	app := httptest.NewServer(h)
	defer app.Close()

	do := func(method, path string) {
		req, _ := http.NewRequest(method, app.URL+path+"?q="+secretQuery+"&email="+secretEmail, nil)
		req.Header.Set("User-Agent", secretUA)
		req.Header.Set("Authorization", "Bearer "+secretToken)
		req.Header.Set("Cookie", "session="+secretToken)
		req.Header.Set("X-Forwarded-For", secretIP)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	do(http.MethodPost, "/v1/instances/demo")
	do(http.MethodGet, "/healthz")
	do(http.MethodGet, "/v1/instances/demo/status")
	do(http.MethodGet, "/no/such/route")

	// span を作った要求の先には sampled、作らなかった要求の先には「記録しない」が伝わる
	mu.Lock()
	if p := parents["/from-op"]; !strings.HasSuffix(p, "-01") {
		t.Errorf("span のある要求の traceparent: %q", p)
	}
	for _, path := range []string{"/from-health", "/from-poll"} {
		if p := parents[path]; !strings.HasSuffix(p, "-00") {
			t.Errorf("%s の traceparent が sampled を落としていない: %q", path, p)
		}
	}
	mu.Unlock()

	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if Enabled() {
		t.Fatal("Shutdown のあとも有効のまま")
	}

	traces, metrics, logs := coll.body("/v1/traces"), coll.body("/v1/metrics"), coll.body("/v1/logs")
	for name, body := range map[string]string{"traces": traces, "metrics": metrics, "logs": logs} {
		if body == "" {
			t.Errorf("%s が届いていない", name)
			continue
		}
		for _, bad := range []string{secretEmail, secretToken, secretUA, secretIP, secretQuery, "/v1/instances/demo", "from-op"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s に禁止の値 %q が入っている", name, bad)
			}
		}
	}
	for _, want := range []string{"POST /v1/instances/{id}", "naas-test", "service.namespace", "GET down"} {
		if !strings.Contains(traces, want) {
			t.Errorf("traces に %q がない", want)
		}
	}
	for _, bad := range []string{"/healthz", "/status", "GET /no/such"} {
		if strings.Contains(traces, bad) {
			t.Errorf("span を作らない要求の span がある: %q", bad)
		}
	}
	for _, want := range []string{"http.server.request.duration", "http.client.request.duration", "/v1/instances/{id}/status", "go.goroutine.count"} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics に %q がない", want)
		}
	}
	for _, bad := range []string{"user_agent", "server.address", "url.scheme"} {
		if strings.Contains(metrics, bad) {
			t.Errorf("metrics に余計なラベル %q がある", bad)
		}
	}
	if !strings.Contains(logs, "[REDACTED_EMAIL]") || !strings.Contains(logs, "instance_id") || !strings.Contains(logs, "error.type") {
		t.Errorf("WARN のログが伏せ字で届いていない")
	}
	if strings.Contains(logs, "failed for") {
		t.Error("エラーの本文を送った")
	}
	if strings.Contains(logs, "info-only-marker") {
		t.Error("INFO のログを送った")
	}
	// 標準出力のログはそのまま残し、trace_id と span_id を足す
	out := stdout.String()
	if !strings.Contains(out, `"trace_id":"`) || !strings.Contains(out, `"span_id":"`) || !strings.Contains(out, "info-only-marker") {
		t.Errorf("標準出力のログに trace_id がない: %s", out)
	}
}

// inMemory は試験用の送り口で計装を始める。
type inMemory struct {
	tel    *Telemetry
	spans  *tracetest.InMemoryExporter
	reader *sdkmetric.ManualReader
	logs   *memLogExporter
}

func setupInMemory(t *testing.T) *inMemory {
	t.Helper()
	m := &inMemory{spans: tracetest.NewInMemoryExporter(), reader: sdkmetric.NewManualReader(), logs: &memLogExporter{}}
	tel, err := setup(context.Background(), Options{ServiceName: "naas-test"}, exporters{span: m.spans, reader: m.reader, log: m.logs})
	if err != nil {
		t.Fatal(err)
	}
	m.tel = tel
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	return m
}

func (m *inMemory) flush(t *testing.T) tracetest.SpanStubs {
	t.Helper()
	if err := m.tel.st.tp.ForceFlush(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m.spans.GetSpans()
}

type memLogExporter struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (e *memLogExporter) Export(_ context.Context, rs []sdklog.Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range rs {
		e.records = append(e.records, r.Clone())
	}
	return nil
}
func (e *memLogExporter) Shutdown(context.Context) error   { return nil }
func (e *memLogExporter) ForceFlush(context.Context) error { return nil }

func TestRouteTemplateAndSpanName(t *testing.T) {
	m := setupInMemory(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := HTTPHandler(mux, mux, nil)
	for _, p := range []string{"/v1/instances/demo?x=1", "/userinfo"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	spans := m.flush(t)
	if len(spans) != 2 {
		t.Fatalf("span の数 %d", len(spans))
	}
	wants := []struct{ name, route string }{{"GET /v1/instances/{id}", "/v1/instances/{id}"}, {"GET /userinfo", "/userinfo"}}
	for i, w := range wants {
		s := spans[i]
		if s.Name != w.name || s.SpanKind != trace.SpanKindServer {
			t.Errorf("span 名 %q（種類 %v）, want %q", s.Name, s.SpanKind, w.name)
		}
		if got := attr(s.Attributes, "http.route"); got != w.route {
			t.Errorf("http.route %q, want %q", got, w.route)
		}
		for _, kv := range s.Attributes {
			if strings.Contains(kv.Value.Emit(), "demo") || strings.Contains(kv.Value.Emit(), "x=1") {
				t.Errorf("実際のパスかクエリーが属性に入っている: %s=%s", kv.Key, kv.Value.Emit())
			}
		}
	}

	// メトリクスのラベルはメソッド、ルート、状態コードだけ
	var rm metricdata.ResourceMetrics
	if err := m.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, mt := range sm.Metrics {
			if mt.Name != "http.server.request.duration" {
				continue
			}
			found = true
			h := mt.Data.(metricdata.Histogram[float64])
			for _, dp := range h.DataPoints {
				if len(dp.Bounds) > 7 {
					t.Errorf("バケットが 8 個を超える: %v", dp.Bounds)
				}
				for _, kv := range dp.Attributes.ToSlice() {
					switch kv.Key {
					case "http.request.method", "http.route", "http.response.status_code":
					default:
						t.Errorf("余計なラベル %s", kv.Key)
					}
				}
			}
		}
	}
	if !found {
		t.Error("http.server.request.duration がない")
	}
}

func TestSkippedAndUnmatchedRequestsHaveNoSpan(t *testing.T) {
	m := setupInMemory(t)
	mux := http.NewServeMux()
	var sampled []bool
	record := func(w http.ResponseWriter, r *http.Request) {
		sampled = append(sampled, trace.SpanContextFromContext(r.Context()).IsSampled())
		// 子の span も作らない
		_, span := StartSpan(r.Context(), "child")
		End(span, nil)
	}
	mux.HandleFunc("GET /healthz", record)
	mux.Handle("GET /static/", http.HandlerFunc(record))
	mux.HandleFunc("GET /instances/{id}/status", record)
	h := HTTPHandler(mux, mux, func(p string) bool {
		return p == "GET /healthz" || p == "GET /static/" || strings.HasSuffix(p, "/status")
	})
	for _, p := range []string{"/healthz", "/static/app.css", "/instances/demo/status", "/nothing"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	if spans := m.flush(t); len(spans) != 0 {
		t.Fatalf("span を作った: %v", spans[0].Name)
	}
	for i, s := range sampled {
		if s {
			t.Errorf("%d 番目の要求の ctx が sampled", i)
		}
	}
}

func TestTransportOnlyWithParent(t *testing.T) {
	m := setupInMemory(t)
	var got []string
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("traceparent"))
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer down.Close()
	c := &http.Client{Transport: Transport("tenant", nil)}

	// 親がない（ポーリングの空振りなど）：span も traceparent もなし
	resp, err := c.Get(down.URL + "/v1/jobs/claim")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// 親がある：子の span と traceparent
	ctx, root := StartRoot(context.Background(), "provisioner.job", attribute.String("job.kind", "provision"), attribute.String("job.id", "J1"))
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, down.URL+"/v1/instances/demo?email="+secretEmail, nil)
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	End(root, nil)

	if got[0] != "" || got[1] == "" {
		t.Fatalf("traceparent: %q", got)
	}
	spans := m.flush(t)
	if len(spans) != 2 {
		t.Fatalf("span の数 %d", len(spans))
	}
	client := spans[0]
	if client.Name != "GET tenant" || client.Parent.SpanID() != spans[1].SpanContext.SpanID() {
		t.Errorf("子の span: %q", client.Name)
	}
	if u := attr(client.Attributes, "url.full"); strings.Contains(u, "/v1/") || strings.Contains(u, "email") {
		t.Errorf("url.full にパスかクエリーが残っている: %q", u)
	}
	if attr(spans[1].Attributes, "job.kind") != "provision" || attr(spans[1].Attributes, "job.id") != "J1" {
		t.Errorf("ジョブの属性: %v", spans[1].Attributes)
	}

	var rm metricdata.ResourceMetrics
	if err := m.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	failures := int64(0)
	for _, sm := range rm.ScopeMetrics {
		for _, mt := range sm.Metrics {
			if mt.Name != "http.client.request.duration" {
				continue
			}
			for _, dp := range mt.Data.(metricdata.Histogram[float64]).DataPoints {
				peer, _ := dp.Attributes.Value("peer.service")
				outcome, _ := dp.Attributes.Value("outcome")
				if peer.AsString() == "tenant" && outcome.AsString() == "failure" {
					failures += int64(dp.Count)
				}
				if dp.Attributes.Len() != 2 {
					t.Errorf("ラベルの数 %d", dp.Attributes.Len())
				}
			}
		}
	}
	if failures != 2 {
		t.Errorf("失敗の数 %d, want 2", failures)
	}
}

func TestEndHidesErrorText(t *testing.T) {
	m := setupInMemory(t)
	_, span := StartRoot(context.Background(), "job")
	End(span, errors.New("smtp: 550 "+secretEmail))
	spans := m.flush(t)
	s := spans[0]
	if s.Status.Description != "" || attr(s.Attributes, "error.type") != "error" {
		t.Errorf("状態 %+v, 属性 %v", s.Status, s.Attributes)
	}
	for _, ev := range s.Events {
		for _, kv := range ev.Attributes {
			if strings.Contains(kv.Value.Emit(), secretEmail) {
				t.Errorf("エラーの本文がイベントに入っている")
			}
		}
	}
}

func TestScrubAttrs(t *testing.T) {
	in := []attribute.KeyValue{
		attribute.String("url.full", "https://user:pw@tenant:8080/v1/users/x?email="+secretEmail),
		attribute.String("url.query", "email="+secretEmail),
		attribute.String("client.address", secretIP),
		attribute.String("network.peer.address", secretIP),
		attribute.String("user_agent.original", secretUA),
		attribute.String("http.request.header.authorization", "Bearer x"),
		attribute.String("exception.message", secretEmail),
		attribute.String("note", "to "+secretEmail),
		attribute.String("instance.id", "demo"),
	}
	out := scrubAttrs(in)
	got := map[string]string{}
	for _, kv := range out {
		got[string(kv.Key)] = kv.Value.Emit()
	}
	if len(got) != 3 || got["url.full"] != "https://tenant:8080" || got["instance.id"] != "demo" ||
		got["note"] != "to [REDACTED_EMAIL]" {
		t.Errorf("scrubAttrs: %v", got)
	}
}

func TestOTLPLogAttrsAllowlist(t *testing.T) {
	for _, a := range []slog.Attr{
		slog.String("path", "/v1/instances/demo"), slog.String("prefix", "hskey-abc"), slog.String("email", secretEmail),
		slog.String("remote", secretIP), slog.String("token", secretToken), slog.String("name", "x"),
		slog.Group("oidc_error", slog.String("parent", "p"), slog.String("description", "d"), slog.String("state", "s")),
		slog.Any("groups", []string{"a"}),
	} {
		if got, ok := otlpAttr(a); ok {
			t.Errorf("%q を送ってしまう: %v", a.Key, got)
		}
	}
	for _, a := range []slog.Attr{
		slog.String("instance_id", "demo"), slog.String("job_id", "J1"), slog.Int("status", 500),
		slog.String("method", "GET"), slog.Int("attempts", 3), slog.Duration("duration", time.Second),
	} {
		if _, ok := otlpAttr(a); !ok {
			t.Errorf("%q を落としてしまう", a.Key)
		}
	}
	// エラーは種類だけ。本文は送らない
	for _, a := range []slog.Attr{
		slog.Any("err", fmt.Errorf("wrap: %w", &testError{msg: "docker logs: " + secretEmail})),
		slog.String("error", "compose up: netbox log tail "+secretToken),
		slog.Any("detail", errors.New(secretToken)),
	} {
		got, ok := otlpAttr(a)
		if !ok || got.Key != "error.type" || strings.Contains(got.Value.String(), secretToken) || strings.Contains(got.Value.String(), secretEmail) {
			t.Errorf("エラーを種類だけにしていない: %v", got)
		}
	}
	if got, _ := otlpAttr(slog.Any("err", fmt.Errorf("x: %w", &testError{}))); got.Value.String() != "*telemetry.testError" {
		t.Errorf("errorKind: %v", got.Value)
	}
	if got, _ := otlpAttr(slog.Any("err", context.DeadlineExceeded)); got.Value.String() != "timeout" {
		t.Errorf("errorKind: %v", got.Value)
	}
	// 許可した名前でも、文字列の ? 以降とメールアドレスは伏せる
	got, _ := otlpAttr(slog.String("instance", "demo?token="+secretToken+" "+secretEmail))
	if v := got.Value.String(); v != "demo?[REDACTED]" {
		t.Errorf("伏せていない: %q", v)
	}
}

type testError struct{ msg string }

func (e *testError) Error() string { return e.msg }

// OTLP には、許可した属性だけが、グループの中は除いて届く（With で付けた属性にも効く）。
func TestOTLPLogHandler(t *testing.T) {
	m := setupInMemory(t)
	var stdout bytes.Buffer
	log := slog.New(m.tel.LogHandler(slog.NewJSONHandler(&stdout, nil))).With("job_id", "J1", "path", "/secret/path")
	log.Warn("w1", "prefix", "hskey", "err", errors.New("body "+secretToken), "status", 502)
	log.WithGroup("oidc_error").Warn("w2", "parent", "p", "description", secretToken, "err", errors.New(secretToken))
	log.Warn(strings.Repeat("あ", 2000))
	if err := m.tel.st.lp.ForceFlush(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.logs.mu.Lock()
	recs := m.logs.records
	m.logs.mu.Unlock()
	if len(recs) != 3 {
		t.Fatalf("ログの数 %d", len(recs))
	}
	got := map[string]string{}
	recs[0].WalkAttributes(func(kv attribute.KeyValue) bool { got[string(kv.Key)] = kv.Value.Emit(); return true })
	if got["job_id"] != "J1" || got["status"] != "502" || got["error.type"] != "*errors.errorString" && got["error.type"] != "error" {
		t.Errorf("属性: %v", got)
	}
	for _, k := range []string{"path", "prefix", "err"} {
		if _, ok := got[k]; ok {
			t.Errorf("%q を送った", k)
		}
	}
	if recs[1].AttributesLen() != 1 { // With の job_id だけ。グループの中は送らない
		recs[1].WalkAttributes(func(kv attribute.KeyValue) bool { t.Errorf("グループの中を送った: %v", kv); return true })
	}
	if b := recs[2].Body().AsString(); len(b) > maxValueLen+len("…") {
		t.Errorf("本文を切っていない: %d バイト", len(b))
	}
	// 標準出力には全文が出る
	if !strings.Contains(stdout.String(), "body "+secretToken) || !strings.Contains(stdout.String(), "/secret/path") {
		t.Error("標準出力のログを削った")
	}
}

func TestLogLimiter(t *testing.T) {
	var out bytes.Buffer
	now := time.Unix(1000, 0)
	l := newLogLimiter(10, 20, slog.New(slog.NewJSONHandler(&out, nil)))
	l.now = func() time.Time { return now }
	allowed := 0
	for range 100 {
		if l.allow() {
			allowed++
		}
	}
	if allowed != 20 {
		t.Fatalf("最初に通した数 %d", allowed)
	}
	now = now.Add(time.Second)
	allowed = 0
	for range 100 {
		if l.allow() {
			allowed++
		}
	}
	if allowed != 10 {
		t.Fatalf("1 秒後に通した数 %d", allowed)
	}
	// 捨てた件数は 1 分に 1 行だけ（最初の 1 件で 1 行、残りは Shutdown で 1 行）
	l.report(true)
	if n := strings.Count(out.String(), "\n"); n > 2 || !strings.Contains(out.String(), `"dropped":`) {
		t.Errorf("知らせ方: %s", out.String())
	}
}

func TestUntraced(t *testing.T) {
	ctx := Untraced(context.Background())
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() || sc.IsSampled() {
		t.Fatalf("Untraced: %v", sc)
	}
}

func TestRouteOf(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "",
		"GET /v1/instances/{id}": "/v1/instances/{id}",
		"/userinfo":              "/userinfo",
		"GET /{$}":               "/{$}",
		"POST example.com/x":     "/x",
	} {
		if got := routeOf(in); got != want {
			t.Errorf("routeOf(%q) = %q, want %q", in, got, want)
		}
	}
	if normalizeMethod("BREW") != "_OTHER" || normalizeMethod("GET") != "GET" {
		t.Error("normalizeMethod")
	}
}

func TestSQLHelpers(t *testing.T) {
	for in, want := range map[string]string{
		"SELECT * FROM t WHERE email = ?": "SELECT",
		"\n  insert into t values (?)":    "INSERT",
		"(SELECT 1)":                      "SELECT",
		"CALL secret_proc('x')":           "OTHER",
	} {
		if got := sqlOperation(in); got != want {
			t.Errorf("sqlOperation(%q) = %q", in, got)
		}
	}
	if got := mysqlErrorNumber("Error 1062 (23000): Duplicate entry '" + secretEmail + "'"); got != "1062" {
		t.Errorf("mysqlErrorNumber: %q", got)
	}
}

// fakeConnector は試験用の database/sql のドライバー。
type fakeConnector struct {
	delay time.Duration
	err   error
}

func (c *fakeConnector) Connect(context.Context) (driver.Conn, error) { return &fakeConn{c: c}, nil }
func (c *fakeConnector) Driver() driver.Driver                        { return nil }

type fakeConn struct{ c *fakeConnector }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *fakeConn) Close() error                        { return nil }
func (c *fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }
func (c *fakeConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	time.Sleep(c.c.delay)
	if c.c.err != nil {
		return nil, c.c.err
	}
	return driver.RowsAffected(1), nil
}

func TestDBEvents(t *testing.T) {
	m := setupInMemory(t)
	old := slowQuery
	slowQuery = 20 * time.Millisecond
	defer func() { slowQuery = old }()

	fake := &fakeConnector{}
	db := sql.OpenDB(WrapConnector(fake))
	defer db.Close()

	ctx, span := StartRoot(context.Background(), "req")
	const q = "INSERT INTO users (email) VALUES (?)"
	if _, err := db.ExecContext(ctx, q, secretEmail); err != nil { // 速くて成功：イベントなし
		t.Fatal(err)
	}
	fake.delay = 30 * time.Millisecond
	if _, err := db.ExecContext(ctx, q, secretEmail); err != nil { // 遅い
		t.Fatal(err)
	}
	fake.delay = 0
	fake.err = errors.New("Error 1062 (23000): Duplicate entry '" + secretEmail + "' for key 'email'")
	if _, err := db.ExecContext(ctx, q, secretEmail); err == nil || err != fake.err { // エラーはそのまま返す
		t.Fatalf("エラーが変わった: %v", err)
	}
	End(span, nil)

	spans := m.flush(t)
	if len(spans) != 1 {
		t.Fatalf("問い合わせごとに span を作った: %d", len(spans))
	}
	evs := spans[0].Events
	if len(evs) != 2 || evs[0].Name != "db.slow_query" || evs[1].Name != "db.error" {
		t.Fatalf("イベント: %+v", evs)
	}
	if attr(evs[1].Attributes, "error.type") != "mysql_1062" || attr(evs[0].Attributes, "db.operation.name") != "INSERT" {
		t.Errorf("イベントの属性: %v / %v", evs[0].Attributes, evs[1].Attributes)
	}
	for _, ev := range evs {
		for _, kv := range ev.Attributes {
			if v := kv.Value.Emit(); strings.Contains(v, secretEmail) || strings.Contains(v, "users") {
				t.Errorf("SQL の本文か値が入っている: %s=%s", kv.Key, v)
			}
		}
	}
}

func attr(kvs []attribute.KeyValue, key string) string {
	for _, kv := range kvs {
		if string(kv.Key) == key {
			return kv.Value.Emit()
		}
	}
	return ""
}

// 構築ジョブのトレースでは、根の span 以外（段階、Docker、HTTP の呼び出し）にも job.kind と job.id が付く。
func TestSpanAttributesFromContext(t *testing.T) {
	m := setupInMemory(t)
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer down.Close()
	c := &http.Client{Transport: Transport("tenant", nil)}

	ctx := WithSpanAttributes(context.Background(), attribute.String("job.kind", "provision"), attribute.String("job.id", "J1"))
	ctx, root := StartRoot(ctx, "job provision")
	stageCtx, stage := StartSpan(ctx, "stage up")
	_, docker := StartClientSpan(stageCtx, "docker compose up")
	End(docker, nil)
	req, _ := http.NewRequestWithContext(stageCtx, http.MethodPost, down.URL+"/v1/jobs/J1/complete", nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	End(stage, nil)
	End(root, nil)
	// ジョブの外の span には付かない
	_, other := StartRoot(context.Background(), "other")
	End(other, nil)

	spans := m.flush(t)
	if len(spans) != 5 {
		t.Fatalf("span の数 %d", len(spans))
	}
	for _, s := range spans {
		kind, id := attr(s.Attributes, "job.kind"), attr(s.Attributes, "job.id")
		if s.Name == "other" {
			if kind != "" || id != "" {
				t.Errorf("ジョブの外の span に付いた: %v", s.Attributes)
			}
			continue
		}
		if kind != "provision" || id != "J1" {
			t.Errorf("%q に job.kind / job.id がない: %v", s.Name, s.Attributes)
		}
	}
}

func TestWithSpanAttributesDisabled(t *testing.T) {
	t.Setenv(EndpointEnv, "")
	ctx := context.Background()
	if WithSpanAttributes(ctx, attribute.String("job.id", "J1")) != ctx {
		t.Error("無効なのに ctx を変えた")
	}
}

// 外からの入口では届いた traceparent を使わず、内部の入口では引き継ぐ。
func TestPublicHandlerIgnoresIncomingTraceparent(t *testing.T) {
	m := setupInMemory(t)
	const incoming = "00-11111111111111111111111111111111-2222222222222222-01"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /x", func(w http.ResponseWriter, r *http.Request) {})
	for _, h := range []http.Handler{PublicHTTPHandler(mux, mux, nil), HTTPHandler(mux, mux, nil)} {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("traceparent", incoming)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	// 外から sampled=00 を送っても、入口では記録する
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("traceparent", "00-33333333333333333333333333333333-4444444444444444-00")
	PublicHTTPHandler(mux, mux, nil).ServeHTTP(httptest.NewRecorder(), req)

	spans := m.flush(t)
	if len(spans) != 3 {
		t.Fatalf("span の数 %d", len(spans))
	}
	if tid := spans[0].SpanContext.TraceID().String(); tid == "11111111111111111111111111111111" || spans[0].Parent.IsValid() {
		t.Errorf("公開の入口が traceparent を引き継いだ: %s", tid)
	}
	if tid := spans[1].SpanContext.TraceID().String(); tid != "11111111111111111111111111111111" {
		t.Errorf("内部の入口が traceparent を引き継がない: %s", tid)
	}
	if spans[2].SpanContext.TraceID().String() == "33333333333333333333333333333333" {
		t.Error("公開の入口が sampled=00 に従った")
	}
}

// 4xx は Error にしない。5xx と通信の失敗だけ Error。WithoutPropagation は traceparent を送らない。
func TestClientSpanStatusAndPropagation(t *testing.T) {
	m := setupInMemory(t)
	var mu sync.Mutex
	var parents []string
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		parents = append(parents, r.Header.Get("traceparent"))
		mu.Unlock()
		code := http.StatusNotFound
		if r.URL.Path == "/5xx" {
			code = http.StatusBadGateway
		}
		w.WriteHeader(code)
	}))
	defer down.Close()
	closed := closedPortURL(t)

	ctx, root := StartRoot(context.Background(), "root")
	for _, tc := range []struct {
		c   *http.Client
		url string
	}{
		{&http.Client{Transport: Transport("tenant", nil)}, down.URL + "/4xx"},
		{&http.Client{Transport: Transport("tenant", nil)}, down.URL + "/5xx"},
		{&http.Client{Transport: Transport("headscale", nil, WithoutPropagation())}, down.URL + "/4xx"},
		{&http.Client{Transport: Transport("tenant", nil)}, closed},
	} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, tc.url, nil)
		if resp, err := tc.c.Do(req); err == nil {
			resp.Body.Close()
		}
	}
	End(root, nil)
	spans := m.flush(t)
	if len(spans) != 5 {
		t.Fatalf("span の数 %d", len(spans))
	}
	wants := []struct {
		name string
		code string
	}{{"GET tenant", "Unset"}, {"GET tenant", "Error"}, {"GET headscale", "Unset"}, {"GET tenant", "Error"}}
	for i, w := range wants {
		if spans[i].Name != w.name || spans[i].Status.Code.String() != w.code {
			t.Errorf("%d: %q %v, want %q %s", i, spans[i].Name, spans[i].Status.Code, w.name, w.code)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(parents) != 3 || parents[0] == "" || parents[1] == "" || parents[2] != "" {
		t.Errorf("traceparent: %q", parents)
	}
}

// links、slice、map の属性も伏せる。
func TestScrubLinksAndNested(t *testing.T) {
	m := setupInMemory(t)
	_, other := StartRoot(context.Background(), "other")
	_, span := m.tel.st.tracer.Start(context.Background(), "s", trace.WithLinks(trace.Link{
		SpanContext: other.SpanContext(),
		Attributes:  []attribute.KeyValue{attribute.String("note", secretEmail), attribute.String("client.address", secretIP)},
	}))
	span.SetAttributes(
		attribute.StringSlice("list", []string{"a?" + secretQuery, secretEmail}),
		attribute.KeyValue{Key: "m", Value: attribute.MapValue(attribute.String("user.email", secretEmail), attribute.String("k", "v?"+secretQuery))},
	)
	span.SetStatus(2, "failed: "+secretEmail)
	span.End()
	other.End()
	// 送り口（scrubExporter）を通った結果を見る
	exp := tracetest.NewInMemoryExporter()
	m.flush(t)
	if err := (scrubExporter{exp}).ExportSpans(context.Background(), m.spans.GetSpans().Snapshots()); err != nil {
		t.Fatal(err)
	}
	for _, s := range exp.GetSpans() {
		all := fmt.Sprint(s.Attributes, s.Links, s.Status.Description)
		for _, bad := range []string{secretEmail, secretIP, secretQuery} {
			if strings.Contains(all, bad) {
				t.Errorf("%q に %q が残っている: %s", s.Name, bad, all)
			}
		}
	}
}

// 長い属性は 1024 バイトで切る。
func TestSpanAttributeLengthLimit(t *testing.T) {
	m := setupInMemory(t)
	_, span := StartRoot(context.Background(), "s", attribute.String("long", strings.Repeat("x", 5000)))
	End(span, nil)
	if got := attr(m.flush(t)[0].Attributes, "long"); len(got) != maxValueLen {
		t.Errorf("長さ %d", len(got))
	}
}

// Shutdown は 2 回目から何もせず、package の Shutdown も同じものを止める。
func TestShutdownIdempotent(t *testing.T) {
	m := setupInMemory(t)
	if err := Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if Enabled() {
		t.Fatal("止まっていない")
	}
	if err := m.tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// 使い回した接続を相手が閉じていたら（EOF）、1 回だけ送り直す。
func TestRetryClosedConn(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		b, _ := io.ReadAll(r.Body)
		if n == 1 {
			// 応答を返さずに接続を閉じる（Collector が keep-alive の接続を閉じたときと同じ EOF）
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}
		if string(b) != "payload" {
			t.Errorf("送り直しの本文: %q", b)
		}
	}))
	defer srv.Close()
	c := exportHTTPClient()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/metrics", strings.NewReader("payload"))
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("送り直さなかった: %v", err)
	}
	resp.Body.Close()
	if calls != 2 {
		t.Errorf("呼んだ回数 %d", calls)
	}
}

// closedPortURL は、何も待ち受けていないポートの URL。
func closedPortURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return "http://" + addr
}

// Collector に届かないとき（応答しない、ポートが閉じている、名前が引けない）も、
// HTTPHandler と Transport を通る要求は待たされない（送信は別のゴルーチンで、待ち行列は上限つき）。
func TestRequestsNotDelayedWhenCollectorUnreachable(t *testing.T) {
	hang := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	defer hanging.Close()
	defer close(hang)
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer down.Close()

	for name, endpoint := range map[string]string{
		"応答しない":     hanging.URL,
		"ポートが閉じている": closedPortURL(t),
		"名前が引けない":   "http://otel-collector.invalid:4318",
	} {
		t.Run(name, func(t *testing.T) {
			old := exportInterval
			exportInterval = 50 * time.Millisecond
			defer func() { exportInterval = old }()
			t.Setenv(EndpointEnv, endpoint)
			t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "20")
			t.Setenv("OTEL_BLRP_SCHEDULE_DELAY", "20")
			var stdout bytes.Buffer
			tel, err := Setup(context.Background(), Options{ServiceName: "it", Logger: slog.New(slog.NewJSONHandler(&stdout, nil))})
			if err != nil {
				t.Fatal(err)
			}
			log := slog.New(tel.LogHandler(slog.NewJSONHandler(io.Discard, nil)))
			client := &http.Client{Transport: Transport("down", nil)}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/x/{id}", func(w http.ResponseWriter, r *http.Request) {
				log.WarnContext(r.Context(), "warn", "instance_id", "demo")
				req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, down.URL, nil)
				resp, err := client.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
			})
			app := httptest.NewServer(HTTPHandler(mux, mux, nil))
			defer app.Close()

			var worst time.Duration
			deadline := time.Now().Add(1500 * time.Millisecond)
			for time.Now().Before(deadline) {
				start := time.Now()
				resp, err := http.Get(app.URL + "/v1/x/demo")
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				worst = max(worst, time.Since(start))
			}
			if worst > 300*time.Millisecond {
				t.Errorf("要求が待たされた: 最大 %v", worst)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			_ = tel.Shutdown(ctx)
			if d := time.Since(start); d > time.Second {
				t.Errorf("Shutdown が ctx の期限を守らない: %v", d)
			}
		})
	}
}

// net/http の errServerClosedIdle も送り直しの対象にする。
func TestClosedConnKinds(t *testing.T) {
	for _, err := range []error{
		io.EOF, io.ErrUnexpectedEOF, fmt.Errorf("x: %w", io.EOF),
		errors.New("http: server closed idle connection"),
	} {
		if !closedConn(err) {
			t.Errorf("%v を送り直さない", err)
		}
	}
	if closedConn(errors.New("dial tcp: connection refused")) {
		t.Error("接続を断られたときまで送り直す")
	}
}

// OTLP に送るログの method は、標準外の値を _OTHER にまとめる。
func TestOTLPLogMethodNormalized(t *testing.T) {
	for in, want := range map[string]string{"GET": "GET", "BREW " + secretToken: "_OTHER"} {
		got, ok := otlpAttr(slog.String("method", in))
		if !ok || got.Value.String() != want {
			t.Errorf("method %q -> %v", in, got.Value)
		}
	}
}

// http.ErrAbortHandler の panic は 500 として数えず、span も Error にしない。ほかの panic は 500。
// どちらの panic も上へ伝える。
func TestPanicStatus(t *testing.T) {
	m := setupInMemory(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /abort", func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) })
	mux.HandleFunc("GET /boom", func(w http.ResponseWriter, r *http.Request) { panic("boom") })
	h := HTTPHandler(mux, mux, nil)
	for _, p := range []string{"/abort", "/boom"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: panic を伝えなかった", p)
				}
			}()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
		}()
	}
	spans := m.flush(t)
	if len(spans) != 2 {
		t.Fatalf("span の数 %d", len(spans))
	}
	if spans[0].Status.Code.String() == "Error" || attr(spans[0].Attributes, "http.response.status_code") == "500" {
		t.Errorf("中断を Error にした: %v %v", spans[0].Status, spans[0].Attributes)
	}
	if spans[1].Status.Code.String() != "Error" || attr(spans[1].Attributes, "http.response.status_code") != "500" {
		t.Errorf("panic を 500 にしていない: %v %v", spans[1].Status, spans[1].Attributes)
	}
}
