package tenant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const instID = "01J0000000000000000000000A"

// fakeTenant は haas-tenant の /control の偽物。resp が返す状態コードと本文を返す。
func fakeTenant(t *testing.T, resp func(r *http.Request) (int, string)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.Header.Get("Authorization") != "Bearer ctl-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"認証が必要です"}}`))
			return
		}
		st, body := resp(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

const okBody = `{"headscale_id":"acme","status":"running","base_url":"http://haas-t-acme-headscale:8080","api_key":"hskey-api-AbCdEf-123_4-` +
	`secretsecretsecretsecretsecretsecretsecretsecretsecretsecretsecretse"}`

func TestControlAndCache(t *testing.T) {
	var gotPath, gotQuery string
	srv, n := fakeTenant(t, func(r *http.Request) (int, string) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		return 200, okBody
	})
	now := time.Unix(1_700_000_000, 0)
	c := New(srv.URL+"/", "ctl-token", time.Second, 30*time.Second, func() time.Time { return now })
	a := Actor{ID: "u-1", Role: "user"}

	ctl, err := c.Control(context.Background(), instID, a)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/instances/"+instID+"/control" || gotQuery != "actor_id=u-1&actor_role=user" {
		t.Errorf("要求が違う: %s ? %s", gotPath, gotQuery)
	}
	if ctl.HeadscaleID != "acme" || ctl.Status != "running" || ctl.BaseURL.String() != "http://haas-t-acme-headscale:8080" ||
		ctl.APIKeyPrefix != "AbCdEf-123_4" || ctl.APIKey == "" {
		t.Errorf("結果が違う: %+v", ctl)
	}

	// 30 秒までは覚えている
	now = now.Add(29 * time.Second)
	if _, err := c.Control(context.Background(), instID, a); err != nil || n.Load() != 1 {
		t.Fatalf("覚えた結果を使うはず: calls=%d err=%v", n.Load(), err)
	}
	// 役割が違えば別に問い合わせる
	if _, err := c.Control(context.Background(), instID, Actor{ID: "u-1", Role: "admin"}); err != nil || n.Load() != 2 {
		t.Fatalf("役割ごとに問い合わせるはず: calls=%d", n.Load())
	}
	// 期限が切れたら問い合わせ直す
	now = now.Add(2 * time.Second)
	if _, err := c.Control(context.Background(), instID, a); err != nil || n.Load() != 3 {
		t.Fatalf("期限が切れたら問い合わせ直すはず: calls=%d", n.Load())
	}
	// Forget で捨てる
	c.Forget(instID)
	if _, err := c.Control(context.Background(), instID, a); err != nil || n.Load() != 4 {
		t.Fatalf("Forget のあとは問い合わせ直すはず: calls=%d", n.Load())
	}
}

func TestControlPrefix(t *testing.T) {
	cases := []struct {
		name, apiKey, given, want string
	}{
		{"キーの本体から（古い形）", "abcdefg.secret", "", "abcdefg"},
		{"キーの本体を優先", "hskey-api-AbCdEf-123_4-secretsecretsecretsecretsecretsecretsecretsecretsecretsecretsecretse", "hskey-api-ZZZZZZZZZZZZ-***", "AbCdEf-123_4"},
		{"本体から取れなければ api_key_prefix（伏せた形）", "opaque-key", "hskey-api-ZZZZZZZZZZZZ-***", "ZZZZZZZZZZZZ"},
		{"api_key_prefix（裸）", "opaque-key", "ZZZZZZZZZZZZ", "ZZZZZZZZZZZZ"},
		{"文字の種類が違えば空", "opaque-key", "ABC/../xyz12", ""},
		{"本体の接頭辞の文字の種類が違えば使わない", "hskey-api-AbC/../xy_12-secretsecretsecretsecretsecretsecretsecretsecretsecretsecretsecret", "", ""},
		{"古い形の文字の種類", "ab/cdef.secret", "", ""},
	}
	for _, tc := range cases {
		body, _ := json.Marshal(map[string]string{"headscale_id": "acme", "status": "running", "base_url": "http://h:8080/api/v1/", "api_key": tc.apiKey, "api_key_prefix": tc.given})
		srv, _ := fakeTenant(t, func(r *http.Request) (int, string) { return 200, string(body) })
		ctl, err := New(srv.URL, "ctl-token", time.Second, 0, nil).Control(context.Background(), instID, Actor{ID: "u", Role: "user"})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		// /api/v1 は外す
		if ctl.BaseURL.String() != "http://h:8080" || ctl.APIKeyPrefix != tc.want {
			t.Errorf("%s: %s %q（期待 %q）", tc.name, ctl.BaseURL, ctl.APIKeyPrefix, tc.want)
		}
	}
}

// 契約に無い形（{"control":{...}} で包んだもの）は読まない
func TestControlWrappedRejected(t *testing.T) {
	srv, _ := fakeTenant(t, func(r *http.Request) (int, string) {
		return 200, `{"control":{"headscale_id":"acme","status":"running","base_url":"http://h:8080","api_key":"abcdefg.secret"}}`
	})
	_, err := New(srv.URL, "ctl-token", time.Second, 0, nil).Control(context.Background(), instID, Actor{ID: "u", Role: "user"})
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("包んだ形は ErrUnavailable のはず: %v", err)
	}
}

func TestControlNotRunningNotCached(t *testing.T) {
	srv, n := fakeTenant(t, func(r *http.Request) (int, string) {
		return 200, `{"headscale_id":"acme","status":"updating","base_url":"","api_key":""}`
	})
	c := New(srv.URL, "ctl-token", time.Second, 30*time.Second, nil)
	for range 2 {
		ctl, err := c.Control(context.Background(), instID, Actor{ID: "u", Role: "user"})
		if err != nil || ctl.Status != "updating" {
			t.Fatalf("updating を返すはず: %+v %v", ctl, err)
		}
	}
	if n.Load() != 2 {
		t.Errorf("稼働中でない結果は覚えない: calls=%d", n.Load())
	}
}

func TestControlErrors(t *testing.T) {
	for _, st := range []int{403, 404, 409, 422} {
		srv, n := fakeTenant(t, func(r *http.Request) (int, string) {
			return st, `{"error":{"code":"x","message":"m","fields":{"actor_id":"必須です"}}}`
		})
		c := New(srv.URL, "ctl-token", time.Second, 30*time.Second, nil)
		for range 2 {
			_, err := c.Control(context.Background(), instID, Actor{ID: "u", Role: "user"})
			var te *Error
			if !errors.As(err, &te) || te.Status != st || te.Code != "x" || te.Fields["actor_id"] != "必須です" {
				t.Fatalf("%d: *Error のはず: %v", st, err)
			}
		}
		if n.Load() != 2 {
			t.Errorf("%d: エラーは覚えない: calls=%d", st, n.Load())
		}
	}

	// トークンの誤りは 401 の *Error
	srv, _ := fakeTenant(t, func(r *http.Request) (int, string) { return 200, okBody })
	_, err := New(srv.URL, "wrong", time.Second, 0, nil).Control(context.Background(), instID, Actor{ID: "u", Role: "user"})
	var te *Error
	if !errors.As(err, &te) || te.Status != 401 {
		t.Errorf("401 のはず: %v", err)
	}

	unavailable := []struct {
		name string
		st   int
		body string
	}{
		{"5xx", 503, `{}`},
		{"JSON でない", 200, `<html>`},
		{"status がない", 200, `{"base_url":"http://h"}`},
		{"base_url が不正", 200, `{"status":"running","base_url":"http://h/evil","api_key":"k"}`},
		{"base_url に利用者情報", 200, `{"status":"running","base_url":"http://u:p@h","api_key":"k"}`},
		{"api_key がない", 200, `{"status":"running","base_url":"http://h"}`},
	}
	for _, tc := range unavailable {
		srv, _ := fakeTenant(t, func(r *http.Request) (int, string) { return tc.st, tc.body })
		_, err := New(srv.URL, "ctl-token", time.Second, 0, nil).Control(context.Background(), instID, Actor{ID: "u", Role: "user"})
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: ErrUnavailable のはず: %v", tc.name, err)
		}
	}

	// 届かない（エラー文に問い合わせを残さない）
	_, err = New("http://127.0.0.1:1", "ctl-token", time.Second, 0, nil).Control(context.Background(), instID, Actor{ID: "secret-actor", Role: "user"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ErrUnavailable のはず: %v", err)
	}
	if strings.Contains(err.Error(), "secret-actor") {
		t.Errorf("エラー文に問い合わせが残っている: %v", err)
	}
}

func TestParseBaseURL(t *testing.T) {
	ok := map[string]string{
		"http://haas-t-a-headscale:8080":         "http://haas-t-a-headscale:8080",
		"http://haas-t-a-headscale:8080/":        "http://haas-t-a-headscale:8080",
		"https://h.example/api/v1":               "https://h.example",
		"http://198.18.20.130:8080/api/v1/":      "http://198.18.20.130:8080",
		"http://[fd00::1]:8080":                  "http://[fd00::1]:8080",
		"http://haas-t-a-headscale:8080/api/v1/": "http://haas-t-a-headscale:8080",
	}
	for in, want := range ok {
		u, err := ParseBaseURL(in)
		if err != nil || u.String() != want {
			t.Errorf("%s: %v %v", in, u, err)
		}
	}
	for _, in := range []string{"", "ftp://h", "http://", "http://h/x", "http://h/api/v1/x", "http://h?x=1", "http://h#f", "http://u@h", "//h", "h:8080", "http://h/api/v1/../x"} {
		if _, err := ParseBaseURL(in); err == nil {
			t.Errorf("%q は断るはず", in)
		}
	}
}

func TestPing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()
	if err := New(srv.URL, "t", time.Second, 0, nil).Ping(context.Background()); err != nil {
		t.Error(err)
	}
	if err := New(srv.URL+"/x", "t", time.Second, 0, nil).Ping(context.Background()); err == nil {
		t.Error("404 はエラー")
	}
}
