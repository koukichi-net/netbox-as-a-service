package oidcop

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
)

func testStorage(t *testing.T) *Storage {
	t.Helper()
	src := "clients:\n  - id: app\n    name: A\n    secret_file: /s\n    redirect_uris: [\"https://app.example.com/cb\"]\n"
	reg, err := clients.Parse([]byte(src), "/", func(string) ([]byte, error) { return []byte(strings.Repeat("s", 40)), nil })
	if err != nil {
		t.Fatal(err)
	}
	ks, err := NewMemoryKeySet("k1")
	if err != nil {
		t.Fatal(err)
	}
	return NewStorage(store.New(nil), reg, ks, time.Now, func() string { return "01TESTID000000000000000000" }, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestCreateAuthRequestRequiresPKCES256(t *testing.T) {
	s := testStorage(t)
	cases := []oidc.AuthRequest{
		{ResponseType: oidc.ResponseTypeCode},
		{ResponseType: oidc.ResponseTypeCode, CodeChallenge: "abc", CodeChallengeMethod: oidc.CodeChallengeMethodPlain},
		{ResponseType: oidc.ResponseTypeCode, CodeChallenge: "abc"},
		{ResponseType: oidc.ResponseTypeIDToken, CodeChallenge: "abc", CodeChallengeMethod: oidc.CodeChallengeMethodS256},
	}
	for i, c := range cases {
		_, err := s.CreateAuthRequest(context.Background(), &c, "")
		var oe *oidc.Error
		if err == nil {
			t.Errorf("[%d] エラーになるはず", i)
			continue
		}
		if e, ok := err.(*oidc.Error); ok {
			oe = e
		}
		if oe == nil || oe.ErrorType != oidc.InvalidRequest {
			t.Errorf("[%d] invalid_request のはず: %v", i, err)
		}
	}
}

func TestAuthorizeClientIDSecret(t *testing.T) {
	s := testStorage(t)
	ctx := context.Background()
	if err := s.AuthorizeClientIDSecret(ctx, "app", strings.Repeat("s", 40)); err != nil {
		t.Errorf("正しい秘密: %v", err)
	}
	for _, c := range [][2]string{{"app", "wrong"}, {"app", ""}, {"nope", strings.Repeat("s", 40)}, {"nope", "x"}} {
		if err := s.AuthorizeClientIDSecret(ctx, c[0], c[1]); err == nil {
			t.Errorf("%v: エラーになるはず", c)
		}
	}
}

func TestClientAdapter(t *testing.T) {
	s := testStorage(t)
	c, err := s.GetClientByClientID(context.Background(), "app")
	if err != nil {
		t.Fatal(err)
	}
	if c.ApplicationType() != op.ApplicationTypeWeb || c.AuthMethod() != oidc.AuthMethodBasic ||
		len(c.GrantTypes()) != 1 || c.GrantTypes()[0] != oidc.GrantTypeCode || c.DevMode() ||
		!c.IsScopeAllowed("groups") || c.IsScopeAllowed("admin") || c.LoginURL("X Y") != "/login?ar=X+Y" {
		t.Errorf("クライアントの設定: %+v", c)
	}
	if _, err := s.GetClientByClientID(context.Background(), "nope"); err == nil {
		t.Error("未知のクライアントはエラー")
	}
}

func TestFillUserinfo(t *testing.T) {
	now := time.Now()
	u := store.User{ID: "U1", Email: "a@example.com", DisplayName: "山田", EmailVerifiedAt: &now, Groups: []string{"naas-admin"}}
	info := new(oidc.UserInfo)
	FillUserinfo(info, u, []string{"openid"})
	if info.Subject != "U1" || info.Email != "" || info.Name != "" || info.Claims != nil {
		t.Errorf("openid だけなら sub だけ: %+v", info)
	}
	info = new(oidc.UserInfo)
	FillUserinfo(info, u, []string{"openid", "profile", "email", "groups"})
	if info.Name != "山田" || info.Email != "a@example.com" || !bool(info.EmailVerified) {
		t.Errorf("%+v", info)
	}
	if g, _ := info.Claims["groups"].([]string); len(g) != 1 || g[0] != "naas-admin" {
		t.Errorf("groups: %v", info.Claims)
	}
	info = new(oidc.UserInfo)
	FillUserinfo(info, store.User{ID: "U2"}, []string{"groups"})
	if g, ok := info.Claims["groups"].([]string); !ok || g == nil || len(g) != 0 {
		t.Errorf("グループがなくても空の配列を出す: %#v", info.Claims)
	}
}

func TestAMRAndAuthRequest(t *testing.T) {
	if got := AMRValues("pwd"); len(got) != 1 || got[0] != "pwd" {
		t.Errorf("%v", got)
	}
	if got := AMRValues("hwk"); strings.Join(got, ",") != "hwk,user" {
		t.Errorf("%v", got)
	}
	if AMRValues("") != nil {
		t.Error("空なら nil")
	}
	maxAge := uint(0)
	a := &AuthRequest{store.AuthRequest{ID: "A", ClientID: "app", Scopes: "openid email", Prompt: "login consent",
		CodeChallenge: "c", CodeChallengeMethod: "S256", MaxAge: &maxAge, Done: true, UserID: "U"}}
	if !a.HasPrompt("login") || a.HasPrompt("none") || !a.Done() || a.GetSubject() != "U" ||
		strings.Join(a.GetScopes(), ",") != "openid,email" || a.GetCodeChallenge().Method != oidc.CodeChallengeMethodS256 ||
		a.GetAudience()[0] != "app" || !a.GetAuthTime().IsZero() {
		t.Errorf("%+v", a)
	}
	if (&AuthRequest{}).GetCodeChallenge() != nil {
		t.Error("challenge がなければ nil")
	}
}

func TestRefreshTokensUnsupported(t *testing.T) {
	s := testStorage(t)
	ctx := context.Background()
	if _, _, _, err := s.CreateAccessAndRefreshTokens(ctx, nil, ""); err == nil {
		t.Error("refresh は使わない")
	}
	if _, err := s.TokenRequestByRefreshToken(ctx, "x"); err == nil {
		t.Error("refresh は使わない")
	}
	if _, _, err := s.GetRefreshTokenInfo(ctx, "app", "x"); err != op.ErrInvalidRefreshToken {
		t.Errorf("%v", err)
	}
	if _, _, err := s.CreateAccessToken(ctx, &fakeTokenRequest{}); err == nil {
		t.Error("認可コード以外からは発行しない")
	}
	algs, _ := s.SignatureAlgorithms(ctx)
	keys, _ := s.KeySet(ctx)
	sk, _ := s.SigningKey(ctx)
	if len(algs) != 1 || len(keys) != 1 || keys[0].Use() != "sig" || sk.ID() != "k1" {
		t.Errorf("鍵: %v %v", algs, keys)
	}
}

type fakeTokenRequest struct{}

func (fakeTokenRequest) GetSubject() string    { return "U" }
func (fakeTokenRequest) GetAudience() []string { return nil }
func (fakeTokenRequest) GetScopes() []string   { return nil }
