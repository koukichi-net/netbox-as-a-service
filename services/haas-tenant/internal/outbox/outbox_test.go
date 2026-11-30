package outbox

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBackoff(t *testing.T) {
	cases := map[int]time.Duration{1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second, 8: 10 * time.Minute, 20: 10 * time.Minute}
	for n, want := range cases {
		if got := backoff(n); got != want {
			t.Errorf("backoff(%d) = %v, want %v", n, got, want)
		}
	}
}

func TestClientSend(t *testing.T) {
	status := http.StatusAccepted
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(status)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t"}
	m := Message{Template: "x", To: "a@b.c", IdempotencyKey: "k"}
	if err := c.Send(context.Background(), m); err != nil || gotAuth != "Bearer t" {
		t.Fatalf("Send: %v %q", err, gotAuth)
	}
	var perm permanentError
	for _, s := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		status = s
		if err := c.Send(context.Background(), m); !errors.As(err, &perm) {
			t.Errorf("%d は再送しない失敗になるべき: %v", s, err)
		}
	}
	for _, s := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict,
		http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		status = s
		if err := c.Send(context.Background(), m); err == nil || errors.As(err, &perm) {
			t.Errorf("%d は再送する失敗になるべき: %v", s, err)
		}
	}
}
