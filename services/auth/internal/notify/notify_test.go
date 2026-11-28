package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSendOK(t *testing.T) {
	var got Message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer tkn" {
			t.Errorf("Authorization: %q", r.Header.Get("Authorization"))
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusAccepted)
		w.Write([]byte(`{"id":"01H"}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tkn")
	m := Message{Template: "verify_email", To: "a@example.com", Data: map[string]string{"name": "A", "verify_url": "u"}, IdempotencyKey: "k1"}
	if err := c.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if got.Template != "verify_email" || got.IdempotencyKey != "k1" || got.Data["verify_url"] != "u" || got.To != "a@example.com" {
		t.Errorf("本文が違います: %+v", got)
	}
}

func TestSendRetriesOn5xx(t *testing.T) {
	var n atomic.Int32
	keys := make(chan string, 5)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m Message
		json.NewDecoder(r.Body).Decode(&m)
		keys <- m.IdempotencyKey
		if n.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "t")
	c.Backoff = time.Millisecond
	if err := c.Send(context.Background(), Message{IdempotencyKey: "same"}); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 3 {
		t.Errorf("3 回試すはず: %d", n.Load())
	}
	close(keys)
	for k := range keys {
		if k != "same" {
			t.Errorf("再試行でも同じ idempotency_key を使うはず: %q", k)
		}
	}
}

func TestSendNoRetryOn4xx(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "t")
	c.Backoff = time.Millisecond
	err := c.Send(context.Background(), Message{})
	if se, ok := err.(*StatusError); !ok || se.Status != 422 {
		t.Fatalf("StatusError 422 のはず: %v", err)
	}
	if n.Load() != 1 {
		t.Errorf("4xx は再試行しないはず: %d", n.Load())
	}
}

func TestSendUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c := NewClient(url, "t")
	c.Backoff = time.Millisecond
	if err := c.Send(context.Background(), Message{}); err == nil {
		t.Fatal("接続できなければエラーのはず")
	}
}
