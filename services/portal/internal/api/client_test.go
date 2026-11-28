package api

import (
	"context"
	"net/http"
	"net/http/httptest"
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
