package password

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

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

func attrsOf(s *tracepb.Span) map[string]string {
	m := map[string]string{}
	for _, kv := range s.Attributes {
		m[kv.Key] = kv.Value.GetStringValue()
	}
	return m
}

// 照合とハッシュは要求の span の子の password.verify / password.hash になる。一致しないことはエラーにせず、
// 結果も属性に載せない。存在しないユーザーの照合（VerifyDummy）も同じ span になる。
// 計算の枠が埋まっていれば、待った時間が password.wait になる。
func TestPasswordSpans(t *testing.T) {
	stop := collectSpans(t)
	h := NewHasher(fast, 1)
	ctx, root := telemetry.StartRoot(context.Background(), "POST /login")
	enc, err := h.Hash(ctx, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := h.Verify(ctx, "wrong password!!", enc); err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	h.VerifyDummy(ctx, "whatever password")

	// 枠を埋めておき、少し待ってから空ける
	h.sem <- struct{}{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if ok, err := h.Verify(ctx, "correct horse battery", enc); err != nil || !ok {
			t.Errorf("ok=%v err=%v", ok, err)
		}
	}()
	time.Sleep(50 * time.Millisecond)
	h.release()
	<-done
	root.End()

	spans := stop()
	counts := map[string]int{}
	var rootID []byte
	for _, s := range spans {
		if s.Name == "POST /login" {
			rootID = s.SpanId
		}
	}
	byID := map[string]*tracepb.Span{}
	for _, s := range spans {
		byID[string(s.SpanId)] = s
	}
	for _, s := range spans {
		counts[s.Name]++
		switch s.Name {
		case "password.hash", "password.verify":
			if string(s.ParentSpanId) != string(rootID) {
				t.Errorf("%s が要求の span の子になっていない", s.Name)
			}
			if a := attrsOf(s); len(a) != 1 || a["hash.algorithm"] != "argon2id" {
				t.Errorf("%s の属性は hash.algorithm だけのはず: %v", s.Name, a)
			}
			if s.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR {
				t.Errorf("%s がエラーになっている", s.Name)
			}
		case "password.wait":
			p := byID[string(s.ParentSpanId)]
			if p == nil || p.Name != "password.verify" {
				t.Errorf("password.wait の親が password.verify ではない")
			}
			if d := s.EndTimeUnixNano - s.StartTimeUnixNano; d < uint64(10*time.Millisecond) {
				t.Errorf("password.wait が待った時間を含んでいない: %dns", d)
			}
		}
	}
	if counts["password.hash"] != 1 || counts["password.verify"] != 3 || counts["password.wait"] != 1 {
		t.Errorf("span の数が違う: %v", counts)
	}
}

// 計装が無効のときは span を作らず、結果も変わらない。
func TestPasswordWithoutTelemetry(t *testing.T) {
	if telemetry.Enabled() {
		t.Skip("計装が有効")
	}
	h := NewHasher(fast, 1)
	ctx := context.Background()
	enc, err := h.Hash(ctx, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := h.Verify(ctx, "correct horse battery", enc); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}
