package clients

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClaimShapes(t *testing.T) {
	for name, body := range map[string]string{
		"wrapped": `{"job":{"id":"j1","type":"provision","attempts":1,"lease_id":"L","instance":{"id":"i1","netbox_id":"acme","owner_email":"a@example.com","plugins":["netbox_bgp"]}}}`,
		"bare":    `{"id":"j1","type":"provision","attempts":1,"instance":{"id":"i1","netbox_id":"acme","owner_email":"a@example.com","plugins":[{"key":"netbox_bgp"}]}}`,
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
			if j.ID != "j1" || j.Instance.NetboxID != "acme" || len(j.Instance.Plugins) != 1 || j.Instance.Plugins[0] != "netbox_bgp" {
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
	if err := tc.Complete(context.Background(), l, Result{NetboxVersion: "4.7.6"}); err != nil {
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
		Result{NetboxVersion: "4.7.6", NetboxImage: "naas-netbox:4.7.6-abc"}); err != nil {
		t.Fatal(err)
	}
	res, _ := got["result"].(map[string]any)
	if got["_path"] != "/v1/jobs/j2/complete" || got["lease_id"] != "lease-2" || res["netbox_image"] != "naas-netbox:4.7.6-abc" || res["netbox_version"] != "4.7.6" {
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
	err := NewNotifier(srv.URL, "t").Send(context.Background(), Message{Template: "instance_ready", To: "a@example.com", Data: map[string]any{"x": 1}, IdempotencyKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if got["_path"] != "/v1/messages" || got["template"] != "instance_ready" || got["idempotency_key"] != "k" {
		t.Errorf("notify body = %v", got)
	}
}
