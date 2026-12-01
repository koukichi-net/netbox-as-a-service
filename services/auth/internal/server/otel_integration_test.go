//go:build integration && no_otel

package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// no_otel で組むと zitadel/oidc は span を作らないので、ライブラリの中で起きた DB のエラーのイベントは、
// 自前の受け口の span（POST /oauth/token）に付く。OIDC の入口の本文は 64KiB を超えたら 413。
// t.Setenv を使うので、t.Parallel は呼ばない（newEnv ではなく newEnvOn を使う）。
func TestOTelDBEventsOnServerSpan(t *testing.T) {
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
	tel, err := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "it"})
	if err != nil {
		t.Fatal(err)
	}
	defer tel.Shutdown(context.Background())

	e := newEnvOn(t, newDB(t), nil) // DB は Setup のあとに開くので、接続は包まれる
	// 認可コードの表を隠し、トークンの交換の中（ライブラリの中）で DB のエラー（1146）を起こす
	if _, err := e.db.Exec("RENAME TABLE oidc_auth_requests TO oidc_auth_requests_hidden"); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {"no-such-code"}, "redirect_uri": {itRPBase + "/cb"}}
	req, _ := http.NewRequest("POST", e.issuer+"/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("app", itSecretA)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode < 400 {
		t.Fatalf("トークンが出た: %d", res.StatusCode)
	}
	if _, err := e.db.Exec("RENAME TABLE oidc_auth_requests_hidden TO oidc_auth_requests"); err != nil {
		t.Fatal(err)
	}

	// 本文の上限（64KiB）を超えたら 413
	big := "x=" + strings.Repeat("a", 65<<10)
	for _, p := range []string{"/oauth/token", "/revoke", "/userinfo", "/end_session", "/authorize"} {
		req, _ := http.NewRequest("POST", e.issuer+p, strings.NewReader(big))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("POST %s: %d, want 413", p, res.StatusCode)
		}
	}

	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var token *tracepb.Span
	for _, s := range spans {
		if !strings.HasPrefix(s.Name, "GET ") && !strings.HasPrefix(s.Name, "POST ") && s.Kind == tracepb.Span_SPAN_KIND_INTERNAL {
			t.Errorf("zitadel の span が作られている: %q", s.Name)
		}
		if s.Name == "POST /oauth/token" && token == nil {
			token = s
		}
	}
	if token == nil {
		t.Fatalf("POST /oauth/token の span がない（%d 本）", len(spans))
	}
	found := false
	for _, ev := range token.Events {
		for _, kv := range ev.Attributes {
			if ev.Name == "db.error" && kv.Key == "error.type" && kv.Value.GetStringValue() == "mysql_1146" {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("DB のエラーのイベントが受け口の span にない: %v", token.Events)
	}
}
