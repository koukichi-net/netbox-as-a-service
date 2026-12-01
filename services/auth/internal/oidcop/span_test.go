package oidcop

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/zitadel/oidc/v3/pkg/op"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// collectSpans は計装を有効にし、送られた span を集める。stop は送り残しを flush して集めた span を返す。
// t.Setenv を使うので、呼ぶテストでは t.Parallel を呼ばない。
func collectSpans(t *testing.T) (stop func() []*tracepb.Span) {
	t.Helper()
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
	t.Cleanup(coll.Close)
	t.Setenv(telemetry.EndpointEnv, coll.URL)
	tel, err := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	return func() []*tracepb.Span {
		if err := tel.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return spans
	}
}

// 計装が有効なとき、ライブラリが ID トークンに署名する計算は token.sign の span になる。
// 署名（ヘッダーの kid を含む）は、鍵をそのまま渡したときとバイト単位で同じ（RS256 は決定的）。
func TestSigningKeySpan(t *testing.T) {
	stop := collectSpans(t)
	s := testStorage(t)
	ctx, root := telemetry.StartRoot(context.Background(), "POST /oauth/token")
	k, err := s.SigningKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := k.(*tracedKey); !ok {
		t.Fatalf("計装が有効なのに包まれていない: %T", k)
	}
	traced, err := op.SignerFromKey(k)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := op.SignerFromKey(s.keys.Signing())
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"iss":"https://id.example.com","sub":"01TESTID000000000000000000","aud":"app"}`)
	jt, err := traced.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	jp, err := plain.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	ct, _ := jt.CompactSerialize()
	cp, _ := jp.CompactSerialize()
	if ct != cp {
		t.Errorf("署名が鍵をそのまま渡したときと違う\n traced=%s\n plain =%s", ct, cp)
	}
	parsed, err := jose.ParseSigned(ct, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		t.Fatal(err)
	}
	if kid := parsed.Signatures[0].Header.KeyID; kid != "k1" {
		t.Errorf("kid = %q", kid)
	}
	keys, _ := s.KeySet(ctx)
	if _, err := parsed.Verify(keys[0].Key()); err != nil {
		t.Errorf("公開鍵で検証できない: %v", err)
	}
	root.End()

	var sign, parent *tracepb.Span
	for _, sp := range stop() {
		switch sp.Name {
		case "token.sign":
			sign = sp
		case "POST /oauth/token":
			parent = sp
		}
	}
	if sign == nil || parent == nil {
		t.Fatal("token.sign か親の span がない")
	}
	if string(sign.ParentSpanId) != string(parent.SpanId) {
		t.Error("token.sign が要求の span の子になっていない")
	}
	if len(sign.Attributes) != 1 || sign.Attributes[0].Key != "signature.algorithm" || sign.Attributes[0].Value.GetStringValue() != "RS256" {
		t.Errorf("属性は signature.algorithm=RS256 だけのはず: %v", sign.Attributes)
	}
}

// 利用側に返す OIDC のエラー（未登録のクライアントなど）は、oidc.access_token.create の span のエラーにしない。
func TestCreateAccessTokenSpanNotErrorOnOIDCError(t *testing.T) {
	stop := collectSpans(t)
	s := testStorage(t)
	ctx, root := telemetry.StartRoot(context.Background(), "POST /oauth/token")
	if _, _, err := s.CreateAccessToken(ctx, &AuthRequest{store.AuthRequest{ClientID: "nope"}}); err == nil {
		t.Fatal("未登録のクライアントでトークンが作られた")
	}
	root.End()
	found := false
	for _, sp := range stop() {
		if sp.Name == "oidc.access_token.create" {
			found = true
			if sp.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR {
				t.Error("OIDC のエラーで span がエラーになっている")
			}
		}
	}
	if !found {
		t.Error("oidc.access_token.create がない")
	}
}

// 計装が無効なときは鍵をそのまま返す（ライブラリの動きを変えない）。
func TestSigningKeyWithoutTelemetry(t *testing.T) {
	if telemetry.Enabled() {
		t.Skip("計装が有効")
	}
	s := testStorage(t)
	k, err := s.SigningKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if k != s.keys.Signing() {
		t.Errorf("鍵が包まれている: %T", k)
	}
}
