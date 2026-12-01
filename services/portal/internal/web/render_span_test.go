package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/telemetry"
)

// 画面の描画は、要求の span の子の template.render になる。属性は画面の名前だけ（docs/otel-design.md 3.2）。
// t.Setenv を使うので t.Parallel は呼ばない。
func TestRenderSpan(t *testing.T) {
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

	s, err := New(Options{
		Portal:     PortalUser,
		OIDC:       oidcrp.New(oidcrp.Config{Issuer: "https://id.example.com", ClientID: "c", RedirectURL: "https://p.example.com/cb"}),
		SessionKey: []byte(strings.Repeat("k", 32)),
		PublicURL:  "https://p.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, root := telemetry.StartRoot(context.Background(), "GET /test")
	r := httptest.NewRequest("GET", "/x?secret=should-not-appear", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	s.RenderError(w, r, http.StatusNotFound)
	root.End()
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d", w.Code)
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	var render, parent *tracepb.Span
	for _, sp := range spans {
		switch sp.Name {
		case "template.render":
			render = sp
		case "GET /test":
			parent = sp
		}
	}
	if render == nil || parent == nil {
		t.Fatalf("span が足りない: %v", spanNames(spans))
	}
	if string(render.ParentSpanId) != string(parent.SpanId) {
		t.Error("template.render が要求の span の子になっていない")
	}
	if render.Kind != tracepb.Span_SPAN_KIND_INTERNAL {
		t.Errorf("kind = %v", render.Kind)
	}
	if len(render.Attributes) != 1 || render.Attributes[0].Key != "template.name" || render.Attributes[0].Value.GetStringValue() != "error" {
		t.Errorf("属性は template.name=error だけのはず: %v", render.Attributes)
	}
}

func spanNames(spans []*tracepb.Span) []string {
	var out []string
	for _, s := range spans {
		out = append(out, s.Name)
	}
	return out
}
