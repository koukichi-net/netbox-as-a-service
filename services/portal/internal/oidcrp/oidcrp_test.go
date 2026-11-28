package oidcrp_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
)

// 公開 URL（issuer）と内部 URL が違うとき、ブラウザー向けの URL は公開のまま、サーバーから呼ぶ URL は内部に差し替える。
func TestInternalURLRewrite(t *testing.T) {
	const issuer = "http://id.public.test"
	f := fakeupstream.New(fakeupstream.Tokens{}, "example.test", issuer)
	f.Seed()
	srv := httptest.NewServer(f)
	defer srv.Close()
	f.AddClient("rp", fakeupstream.OIDCClient{Secret: "s", RedirectURIs: []string{"http://rp.test/cb"}, PostLogoutURIs: []string{"http://rp.test/"}})
	c := oidcrp.New(oidcrp.Config{Issuer: issuer, InternalURL: srv.URL, ClientID: "rp", ClientSecret: "s", RedirectURL: "http://rp.test/cb"})
	ctx := context.Background()
	authz, err := c.AuthCodeURL(ctx, "st", "no", "verifier-verifier-verifier-verifier-verifier-1234")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(authz, issuer+"/authorize?") {
		t.Errorf("authorize URL = %q", authz)
	}
	es := c.EndSessionURL(ctx, "http://rp.test/")
	if !strings.HasPrefix(es, issuer+"/end_session?") || strings.Contains(es, "id_token_hint") ||
		!strings.Contains(es, "client_id=rp") || !strings.Contains(es, "post_logout_redirect_uri=") {
		t.Errorf("end_session URL = %q", es)
	}
	// userinfo は内部 URL へ
	tok := f.IssueToken(fakeupstream.SatoID, "rp")
	info, err := c.UserInfo(ctx, tok)
	if err != nil || info.Subject != fakeupstream.SatoID || info.Email != fakeupstream.DemoUserEmail {
		t.Fatalf("userinfo: %v %+v", err, info)
	}
	if _, err := c.UserInfo(ctx, "nope"); !errors.Is(err, oidcrp.ErrInvalidToken) {
		t.Errorf("invalid token: %v", err)
	}
	// コードの交換と ID トークンの検証（鍵も内部 URL から取る）
	const verifier = "verifier-verifier-verifier-verifier-verifier-1234"
	toks, err := c.Exchange(ctx, codeFor(t, f, authz), verifier, "no")
	if err != nil || toks.Subject != fakeupstream.SatoID || toks.AccessToken == "" {
		t.Fatalf("exchange: %v %+v", err, toks)
	}
	// revocation も内部 URL へ。失効したら userinfo は通らない
	if err := c.Revoke(ctx, toks.AccessToken); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if f.TokenValid(toks.AccessToken) {
		t.Error("token still valid after revoke")
	}
	if _, err := c.UserInfo(ctx, toks.AccessToken); !errors.Is(err, oidcrp.ErrInvalidToken) {
		t.Errorf("userinfo after revoke: %v", err)
	}
	// PKCE の verifier が違えば通らない
	if _, err := c.Exchange(ctx, codeFor(t, f, authz), "another-verifier-another-verifier-another-12", "no"); err == nil {
		t.Error("exchange with a wrong verifier succeeded")
	}
	// nonce が違えば通らない
	if _, err := c.Exchange(ctx, codeFor(t, f, authz), verifier, "other"); err == nil {
		t.Error("exchange with a wrong nonce succeeded")
	}
}

// codeFor は偽の auth で佐藤さんを選び、認可コードを返す。
func codeFor(t *testing.T, f *fakeupstream.Fake, authz string) string {
	t.Helper()
	u, _ := url.Parse(authz)
	form := u.Query()
	form.Set("sub", fakeupstream.SatoID)
	req := httptest.NewRequest("POST", "/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r := httptest.NewRecorder()
	f.ServeHTTP(r, req)
	loc, _ := url.Parse(r.Header().Get("Location"))
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("no code: %d %s", r.Code, r.Body.String())
	}
	return code
}

func TestIssuerMismatchIsRejected(t *testing.T) {
	f := fakeupstream.New(fakeupstream.Tokens{}, "example.test", "http://id.other.test")
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := oidcrp.New(oidcrp.Config{Issuer: "http://id.public.test", InternalURL: srv.URL, ClientID: "rp", ClientSecret: "s"})
	if _, err := c.AuthCodeURL(context.Background(), "a", "b", "c"); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Errorf("err = %v", err)
	}
}
