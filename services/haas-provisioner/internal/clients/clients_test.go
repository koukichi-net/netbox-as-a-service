package clients

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/joblog"
)

func TestClaimShapes(t *testing.T) {
	for name, body := range map[string]string{
		"wrapped": `{"job":{"id":"j1","type":"provision","attempts":1,"lease_id":"L","instance":{"id":"i1","headscale_id":"acme","owner_email":"a@example.com","user_config":{"dns":{"magic_dns":true}}}}}`,
		"bare":    `{"id":"j1","type":"provision","attempts":1,"instance":{"id":"i1","headscale_id":"acme","owner_email":"a@example.com","user_config":"dns:\n  magic_dns: true\n"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/v1/jobs/claim" || r.Method != http.MethodPost {
					http.Error(w, "bad", 400)
					return
				}
				var in map[string]string
				json.NewDecoder(r.Body).Decode(&in)
				if in["worker_id"] != "w1" {
					http.Error(w, "bad worker", 400)
					return
				}
				io.WriteString(w, body)
			}))
			defer srv.Close()
			j, err := NewTenant(srv.URL, "tok").Claim(context.Background(), "w1")
			if err != nil {
				t.Fatal(err)
			}
			if name == "wrapped" && j.LeaseID != "L" {
				t.Errorf("lease_id = %q", j.LeaseID)
			}
			if j.ID != "j1" || j.Instance.HeadscaleID != "acme" || !strings.Contains(string(j.Instance.UserConfig), "magic_dns") {
				t.Errorf("job = %+v", j)
			}
		})
	}
}

func TestClaimNoContentAndErrors(t *testing.T) {
	status := http.StatusNoContent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status == http.StatusConflict {
			w.WriteHeader(status)
			io.WriteString(w, `{"error":{"code":"lock_lost","message":"x"}}`)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	tc := NewTenant(srv.URL, "tok")
	j, err := tc.Claim(context.Background(), "w1")
	if err != nil || j != nil {
		t.Fatalf("204: job=%v err=%v", j, err)
	}
	l := Lease{JobID: "j1", WorkerID: "w1", LeaseID: "L1"}
	status = http.StatusConflict
	if err := tc.Heartbeat(context.Background(), l); !errors.Is(err, ErrLockLost) {
		t.Errorf("heartbeat 409: %v", err)
	}
	if err := tc.Release(context.Background(), l); !errors.Is(err, ErrLockLost) {
		t.Errorf("release 409: %v", err)
	}
	status = http.StatusNoContent
	if err := tc.Complete(context.Background(), l, Result{HeadscaleVersion: "0.29.8"}); err != nil {
		t.Error(err)
	}
}

func TestFailAndNotifyBodies(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		json.NewDecoder(r.Body).Decode(&got)
		got["_path"] = r.URL.Path
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"id":"m1"}`)
	}))
	defer srv.Close()
	tc := NewTenant(srv.URL, "t")
	l := Lease{JobID: "j/1", WorkerID: "w1", LeaseID: "lease-1"}
	if err := tc.Fail(context.Background(), l, Failure{Error: "boom", Retryable: true, RolledBack: true}); err != nil {
		t.Fatal(err)
	}
	if got["_path"] != "/v1/jobs/j/1/fail" && got["_path"] != "/v1/jobs/j%2F1/fail" || got["error"] != "boom" || got["retryable"] != true ||
		got["worker_id"] != "w1" || got["lease_id"] != "lease-1" || got["rolled_back"] != true {
		t.Errorf("fail body = %v", got)
	}
	if err := tc.Complete(context.Background(), Lease{JobID: "j2", WorkerID: "w1", LeaseID: "lease-2"},
		Result{HeadscaleVersion: "0.29.8", HeadscaleImage: "ghcr.io/juanfont/headscale:0.29.8@sha256:abc", APIKey: "hskey-api-x"}); err != nil {
		t.Fatal(err)
	}
	res, _ := got["result"].(map[string]any)
	if got["_path"] != "/v1/jobs/j2/complete" || got["lease_id"] != "lease-2" || res["headscale_image"] != "ghcr.io/juanfont/headscale:0.29.8@sha256:abc" ||
		res["headscale_version"] != "0.29.8" || res["api_key"] != "hskey-api-x" {
		t.Errorf("complete body = %v", got)
	}
	for op, call := range map[string]func() error{
		"heartbeat": func() error {
			return tc.Heartbeat(context.Background(), Lease{JobID: "j3", WorkerID: "w1", LeaseID: "lease-3"})
		},
		"release": func() error {
			return tc.Release(context.Background(), Lease{JobID: "j3", WorkerID: "w1", LeaseID: "lease-3"})
		},
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
		if got["_path"] != "/v1/jobs/j3/"+op || got["lease_id"] != "lease-3" || got["worker_id"] != "w1" {
			t.Errorf("%s body = %v", op, got)
		}
	}
	err := NewNotifier(srv.URL, "t").Send(context.Background(), Message{Template: "haas_instance_ready", To: "a@example.com", Data: map[string]any{"x": 1}, IdempotencyKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if got["_path"] != "/v1/messages" || got["template"] != "haas_instance_ready" || got["idempotency_key"] != "k" {
		t.Errorf("notify body = %v", got)
	}
}

// user_config は無い・null・オブジェクト・YAML の文字列を受け、それ以外（配列や数）は断る
func TestUserConfigShapes(t *testing.T) {
	for _, c := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{`{}`, "", false},
		{`{"user_config":null}`, "", false},
		{`{"user_config":{"a":1}}`, `{"a":1}`, false},
		{`{"user_config":"a: 1\n"}`, "a: 1\n", false},
		{`{"user_config":[1]}`, "", true},
		{`{"user_config":3}`, "", true},
	} {
		var inst Instance
		err := json.Unmarshal([]byte(c.in), &inst)
		if (err != nil) != c.wantErr || (err == nil && string(inst.UserConfig) != c.want) {
			t.Errorf("%s: got %q err=%v", c.in, inst.UserConfig, err)
		}
	}
}

// complete の result の api_key は空なら送らない（reconfigure）
func TestResultOmitsEmptyAPIKey(t *testing.T) {
	b, _ := json.Marshal(Result{HeadscaleVersion: "0.29.8", HeadscaleImage: "img"})
	if strings.Contains(string(b), "api_key") {
		t.Errorf("result = %s", b)
	}
}

// AppendLogs は docs/job-log-design.md 3.1 の形で送り、409 を ErrLockLost にする。
func TestAppendLogs(t *testing.T) {
	status := http.StatusNoContent
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/jobs/j%2F1/logs" && r.URL.RawPath != "/v1/jobs/j%2F1/logs" {
			http.Error(w, "bad path "+r.URL.Path, 400)
			return
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	tc := NewTenant(srv.URL, "tok")
	l := Lease{JobID: "j/1", WorkerID: "w1", LeaseID: "L1"}
	ts := time.Date(2026, 12, 1, 1, 2, 3, 456_000_000, time.UTC)
	lines := []joblog.Line{{TS: ts, Stage: "up", Stream: "step", Source: "compose", Level: "info", Message: "Container x Started"}}
	if err := tc.AppendLogs(context.Background(), l, lines); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	want := `{"lease_id":"L1","lines":[{"level":"info","message":"Container x Started","source":"compose","stage":"up","stream":"step","ts":"2026-12-01T01:02:03.456Z"}],"worker_id":"w1"}`
	if string(b) != want {
		t.Errorf("body = %s", b)
	}
	status = http.StatusConflict
	if err := tc.AppendLogs(context.Background(), l, lines); !errors.Is(err, ErrLockLost) {
		t.Errorf("409: %v", err)
	}
}
