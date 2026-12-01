package headscale

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/telemetry"
)

// Headscale の API の呼び出し 1 回は headscale.api の span になり、HTTP の往復（client span）はその子になる。
// 属性はメソッド、API の種類、結果だけ（URL、利用者名、ID、API キーは載せない）。Headscale が 4xx で断ったものは
// エラーにせず、5xx や届かないものはエラーにする。t.Setenv を使うので t.Parallel は呼ばない。
func TestRelaySpan(t *testing.T) {
	var mu sync.Mutex
	var spans []*tracepb.Span
	coll := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			b, _ := io.ReadAll(r.Body)
			var req coltracepb.ExportTraceServiceRequest
			if err := proto.Unmarshal(b, &req); err != nil {
				t.Errorf("unmarshal: %v", err)
			}
			mu.Lock()
			for _, rs := range req.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					spans = append(spans, ss.Spans...)
				}
			}
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer coll.Close()
	t.Setenv(telemetry.EndpointEnv, coll.URL)
	tel, err := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer tel.Shutdown(context.Background())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/user/"):
			_, _ = w.Write([]byte(`{"user":{"id":"3","name":"bob@x"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/node/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":5,"message":"node not found"}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	c := New(time.Second)
	ctx, root := telemetry.StartRoot(context.Background(), "POST /v1/instances/{id}/users/{uid}/rename")
	if _, err := c.RenameUser(ctx, target(t, srv), 3, "bob@x"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetNode(ctx, target(t, srv), 9); err == nil {
		t.Fatal("404 はエラー")
	}
	if _, err := c.ListPreAuthKeys(ctx, target(t, srv)); err == nil {
		t.Fatal("500 はエラー")
	}
	root.End()
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	byID := map[string]*tracepb.Span{}
	for _, s := range spans {
		byID[string(s.SpanId)] = s
	}
	type result struct {
		resource, outcome string
		isError           bool
	}
	var got []result
	clients := 0
	for _, s := range spans {
		for _, kv := range s.Attributes {
			v := kv.Value.GetStringValue()
			if strings.Contains(v, "bob") || strings.Contains(v, "PREFIX") || strings.Contains(v, "127.0.0.1") || strings.Contains(v, "/api/") {
				t.Errorf("%s に載せてはいけない値: %s=%s", s.Name, kv.Key, v)
			}
		}
		switch s.Name {
		case "headscale.api":
			a := map[string]string{}
			for _, kv := range s.Attributes {
				a[kv.Key] = kv.Value.GetStringValue()
			}
			got = append(got, result{a["headscale.resource"], a["headscale.outcome"], s.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR})
		case "POST headscale", "GET headscale":
			clients++
			if p := byID[string(s.ParentSpanId)]; p == nil || p.Name != "headscale.api" {
				t.Errorf("%s の親が headscale.api ではない", s.Name)
			}
		}
	}
	want := []result{{"user", "success", false}, {"node", "rejected", false}, {"preauthkey", "failure", true}}
	if len(got) != len(want) {
		t.Fatalf("headscale.api が %d 本: %+v", len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d 本目: %+v, want %+v", i, got[i], want[i])
		}
	}
	if clients != 3 {
		t.Errorf("client span が %d 本", clients)
	}
}
