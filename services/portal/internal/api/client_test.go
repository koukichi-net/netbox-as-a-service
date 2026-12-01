package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestErrorDecoding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth header = %q", r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/v1/users/u1/groups":
			w.WriteHeader(422)
			_, _ = w.Write([]byte(`{"error":{"code":"validation_failed","message":"bad","fields":{"groups":"invalid"}}}`))
		case "/v1/instances/x":
			w.WriteHeader(404)
		case "/v1/instances/y/approve":
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"no"}}`))
		default:
			w.WriteHeader(502)
		}
	}))
	defer srv.Close()
	a := NewAuthAdmin(srv.URL, "tok", nil)
	_, err := a.SetGroups(context.Background(), "u1", nil)
	e, ok := err.(*Error)
	if !ok || e.Code != "validation_failed" || e.Fields["groups"] != "invalid" || e.Status != 422 {
		t.Fatalf("err = %#v", err)
	}
	tn := NewTenant(srv.URL, "tok", nil)
	if _, err := tn.GetInstance(context.Background(), "x"); !IsNotFound(err) || CodeOf(err) != "not_found" {
		t.Errorf("404: %v", err)
	}
	if err := tn.Approve(context.Background(), "y", "a"); CodeOf(err) != "forbidden" {
		t.Errorf("403: %v", err)
	}
	if _, err := tn.Stats(context.Background()); CodeOf(err) != CodeUnavailable {
		t.Errorf("502: %v", err)
	}
	down := NewTenant("http://127.0.0.1:1", "tok", nil)
	if _, err := down.Stats(context.Background()); CodeOf(err) != CodeUnavailable {
		t.Errorf("down: %v", err)
	}
}

// SetPluginsAndMCP は plugins が nil なら plugins を送らない（tenant はプラグインを今のままにする）。空なら空の配列を送る。
func TestSetPluginsAndMCPOmitsNilPlugins(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		bodies = append(bodies, m)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"instance":{}}`))
	}))
	defer srv.Close()
	tn := NewTenant(srv.URL, "t", srv.Client())
	if err := tn.SetPluginsAndMCP(context.Background(), "I1", "u1", RoleUser, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := tn.SetPluginsAndMCP(context.Background(), "I1", "u1", RoleUser, []string{}, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := bodies[0]["plugins"]; ok || bodies[0]["mcp_enabled"] != true {
		t.Errorf("nil plugins: %v", bodies[0])
	}
	if ps, ok := bodies[1]["plugins"].([]any); !ok || len(ps) != 0 || bodies[1]["mcp_enabled"] != false {
		t.Errorf("empty plugins: %v", bodies[1])
	}
}

// Job と JobLogLine の項目の名前は、設計書（docs/job-log-design.md 3.2、3.4）と同じ。
func TestJobFieldNames(t *testing.T) {
	if got := strings.Join(jsonTags(Job{}), ","); got != "attempts,created_at,finished_at,id,instance_id,started_at,status,type" {
		t.Errorf("Job: %s", got)
	}
	if got := strings.Join(jsonTags(JobLogLine{}), ","); got != "attempt,level,message,seq,source,stage,stream,ts" {
		t.Errorf("JobLogLine: %s", got)
	}
	if got := JobLogPath("01J/X", -1, 500); got != "/v1/jobs/01J%2FX/logs?after=0&limit=500" {
		t.Errorf("path: %s", got)
	}
	if got := InstanceJobsPath("01JI", 20); got != "/v1/instances/01JI/jobs?limit=20" {
		t.Errorf("path: %s", got)
	}
}
