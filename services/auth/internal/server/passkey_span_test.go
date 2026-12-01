package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-webauthn/webauthn/webauthn"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// passkey.verify は、検証の失敗（利用者側の結果）をエラーにせず passkey.outcome=rejected にする。
// サーバー側の障害だけを error（span のエラー）にする。t.Setenv を使うので t.Parallel は呼ばない。
func TestPasskeyVerifySpanOutcome(t *testing.T) {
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

	wa, err := webauthn.New(&webauthn.Config{RPID: "id.example.com", RPDisplayName: "test", RPOrigins: []string{"https://id.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, root := telemetry.StartRoot(context.Background(), "POST /passkeys/reauth/finish")
	r := httptest.NewRequest("POST", "/passkeys/reauth/finish", strings.NewReader(`{"id":"x","type":"public-key"}`)).WithContext(ctx)

	// 1. ライブラリが断った応答（利用者側の結果）
	vr, span := startPasskeyVerify(r, "reauth")
	wu := &waUser{u: store.User{ID: "01TESTID000000000000000000"}}
	_, verr := wa.FinishLogin(wu, webauthn.SessionData{Challenge: "c", UserID: []byte(wu.u.ID)}, vr)
	if verr == nil {
		t.Fatal("でたらめな応答が通った")
	}
	endPasskeyVerify(span, verr, nil)
	// 2. 成功
	_, span = startPasskeyVerify(r, "login")
	endPasskeyVerify(span, nil, nil)
	// 3. サーバー側の障害（ログインの中で DB を読めない）
	_, span = startPasskeyVerify(r, "login")
	endPasskeyVerify(span, errors.New("verify failed"), errors.New("db down"))
	root.End()
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	type result struct {
		ceremony, outcome string
		isError           bool
	}
	var got []result
	for _, s := range spans {
		if s.Name != "passkey.verify" {
			continue
		}
		a := map[string]string{}
		for _, kv := range s.Attributes {
			a[kv.Key] = kv.Value.GetStringValue()
		}
		got = append(got, result{a["passkey.ceremony"], a["passkey.outcome"], s.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR})
	}
	want := []result{{"reauth", "rejected", false}, {"login", "ok", false}, {"login", "error", true}}
	if len(got) != len(want) {
		t.Fatalf("passkey.verify が %d 本: %+v", len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d 本目: %+v, want %+v", i, got[i], want[i])
		}
	}
}
