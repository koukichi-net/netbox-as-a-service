package worker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/telemetry"
)

// ジョブ 1 件が 1 本のトレースになり、根の span 以外（段階の span）にも job.kind と job.id が付く。
func TestJobTraceAttributes(t *testing.T) {
	var mu sync.Mutex
	var reqs []*coltracepb.ExportTraceServiceRequest
	coll := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			b, _ := io.ReadAll(r.Body)
			var req coltracepb.ExportTraceServiceRequest
			if err := proto.Unmarshal(b, &req); err != nil {
				t.Errorf("unmarshal: %v", err)
			}
			mu.Lock()
			reqs = append(reqs, &req)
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

	e := newEnv(t)
	j := job("provision", "acme", dnsA)
	if ft := e.runJobs(t, j); len(ft.completed) != 1 {
		t.Fatalf("completed=%v failed=%+v", ft.completed, ft.failed)
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	names := map[string]bool{}
	traces := map[string]bool{}
	for _, req := range reqs {
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					names[s.Name] = true
					traces[string(s.TraceId)] = true
					got := map[string]string{}
					for _, kv := range s.Attributes {
						got[kv.Key] = kv.Value.GetStringValue()
					}
					if got["job.kind"] != "provision" || got["job.id"] != j.ID {
						t.Errorf("%q に job.kind / job.id がない: %v", s.Name, got)
					}
				}
			}
		}
	}
	for _, want := range []string{"job provision", "stage image", "stage up", "stage wait_healthy", "stage api_key", "stage route", "stage notify",
		// 段階の中の処理（docs/otel-design.md 3.2「サービスの中の span」）
		"config.render", "subnet.allocate", "compose.render", "state.write", "traefik.render"} {
		if !names[want] {
			t.Errorf("span %q がない（あるもの: %v）", want, names)
		}
	}
	if len(traces) != 1 {
		t.Errorf("ジョブ 1 件のトレースが %d 本", len(traces))
	}
}

// config.render は、利用者の設定の誤りを span のエラーにせず config.outcome=invalid にする（作れたときは ok）。
func TestConfigRenderOutcome(t *testing.T) {
	var mu sync.Mutex
	var reqs []*coltracepb.ExportTraceServiceRequest
	coll := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			b, _ := io.ReadAll(r.Body)
			var req coltracepb.ExportTraceServiceRequest
			if err := proto.Unmarshal(b, &req); err != nil {
				t.Errorf("unmarshal: %v", err)
			}
			mu.Lock()
			reqs = append(reqs, &req)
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

	e := newEnv(t)
	good := job("provision", "acme", dnsA)
	bad := job("provision", "broken", `{"noise.private_key_path": "/etc/passwd"}`)
	ft := e.runJobs(t, good, bad)
	if len(ft.completed) != 1 || len(ft.failed) != 1 {
		t.Fatalf("completed=%v failed=%+v", ft.completed, ft.failed)
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	type result struct {
		outcome string
		isError bool
	}
	got := map[string]result{}
	for _, req := range reqs {
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					if s.Name != "config.render" {
						continue
					}
					a := map[string]string{}
					for _, kv := range s.Attributes {
						a[kv.Key] = kv.Value.GetStringValue()
					}
					got[a["job.id"]] = result{a["config.outcome"], s.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR}
				}
			}
		}
	}
	if r := got[good.ID]; r != (result{"ok", false}) {
		t.Errorf("正しい設定: %+v", r)
	}
	if r := got[bad.ID]; r != (result{"invalid", false}) {
		t.Errorf("誤った設定: %+v（利用者の誤りは span のエラーにしない）", r)
	}
}
