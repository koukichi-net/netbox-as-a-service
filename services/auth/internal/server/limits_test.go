package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// OIDC の入口の本文は 64KiB まで。超えたら 413 を返し、次のハンドラーを呼ばない。
func TestOAuthBodyLimit(t *testing.T) {
	var got string
	called := 0
	h := maxBody(oauthMaxBody, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		b, _ := io.ReadAll(r.Body)
		got = string(b)
	}))
	// ちょうど上限：通る（本文はそのまま読める）
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(strings.Repeat("a", oauthMaxBody))))
	if rec.Code != http.StatusOK || called != 1 || len(got) != oauthMaxBody {
		t.Fatalf("上限ちょうど: %d called=%d len=%d", rec.Code, called, len(got))
	}
	// Content-Length で分かる超過と、長さの分からない（chunked）超過
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(strings.Repeat("a", oauthMaxBody+1))),
		func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/revoke", io.NopCloser(strings.NewReader(strings.Repeat("a", oauthMaxBody+1))))
			r.ContentLength = -1
			return r
		}(),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "invalid_request") {
			t.Errorf("%s: %d %s", req.URL.Path, rec.Code, rec.Body.String())
		}
	}
	if called != 1 {
		t.Errorf("上限を超えたのに次を呼んだ: %d", called)
	}
}
