// Package oidcop は zitadel/oidc の OpenID Provider に渡す Storage を、auth の DB の上に実装する。
// JWT の署名や暗号はライブラリに任せ、ここでは保存と取り出し、クレームの組み立てだけを行う。
package oidcop

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

const (
	// AuthRequestTTL は認可リクエスト（ログイン画面で操作できる時間）の有効期間。
	AuthRequestTTL = 30 * time.Minute
	// AuthCodeTTL は認可コードの有効期間。
	AuthCodeTTL = 2 * time.Minute
)

// EndSessionFunc は end_session を受けたときの処理。戻り先の URL を返す。
type EndSessionFunc func(ctx context.Context, req *op.EndSessionRequest) (string, error)

// Storage は op.Storage の実装。
type Storage struct {
	st      *store.Store
	clients *clients.Registry
	keys    *KeySet
	now     func() time.Time
	newID   func() string
	log     *slog.Logger
	// OnEndSession は end_session の処理。server が設定する。
	OnEndSession EndSessionFunc
}

var (
	_ op.Storage                        = (*Storage)(nil)
	_ op.CanSetUserinfoFromRequest      = (*Storage)(nil)
	_ op.CanTerminateSessionFromRequest = (*Storage)(nil)
)

// NewStorage は Storage を作る。
func NewStorage(st *store.Store, reg *clients.Registry, keys *KeySet, now func() time.Time, newID func() string, log *slog.Logger) *Storage {
	return &Storage{st: st, clients: reg, keys: keys, now: now, newID: newID, log: log}
}

func (s *Storage) nowUTC() time.Time { return s.now().UTC().Truncate(time.Microsecond) }

// ---- 認可リクエスト ----

// AuthRequest は store.AuthRequest を op.AuthRequest に合わせる。
type AuthRequest struct {
	store.AuthRequest
}

var _ op.AuthRequest = (*AuthRequest)(nil)

func (a *AuthRequest) GetID() string    { return a.ID }
func (a *AuthRequest) GetACR() string   { return "" }
func (a *AuthRequest) GetAMR() []string { return AMRValues(a.AMR) }
func (a *AuthRequest) GetAudience() []string {
	return []string{a.ClientID}
}
func (a *AuthRequest) GetAuthTime() time.Time {
	if a.AuthTime == nil {
		return time.Time{}
	}
	return *a.AuthTime
}
func (a *AuthRequest) GetClientID() string { return a.ClientID }
func (a *AuthRequest) GetCodeChallenge() *oidc.CodeChallenge {
	if a.CodeChallenge == "" {
		return nil
	}
	return &oidc.CodeChallenge{Challenge: a.CodeChallenge, Method: oidc.CodeChallengeMethod(a.CodeChallengeMethod)}
}
func (a *AuthRequest) GetNonce() string                   { return a.Nonce }
func (a *AuthRequest) GetRedirectURI() string             { return a.RedirectURI }
func (a *AuthRequest) GetResponseType() oidc.ResponseType { return oidc.ResponseType(a.ResponseType) }
func (a *AuthRequest) GetResponseMode() oidc.ResponseMode { return oidc.ResponseMode(a.ResponseMode) }
func (a *AuthRequest) GetScopes() []string                { return strings.Fields(a.Scopes) }
func (a *AuthRequest) GetState() string                   { return a.State }
func (a *AuthRequest) GetSubject() string                 { return a.UserID }
func (a *AuthRequest) Done() bool                         { return a.AuthRequest.Done }

// AMRValues は保存した amr を ID トークンの amr に変える（RFC 8176）。
func AMRValues(amr string) []string {
	switch amr {
	case "pwd":
		return []string{"pwd"}
	case "hwk":
		// パスキーは UV 必須なので、持っていること（hwk）と本人確認（user）の両方を満たす
		return []string{"hwk", "user"}
	}
	return nil
}

// CreateAuthRequest は認可リクエストを保存する。PKCE（S256）がなければ受け付けない。
func (s *Storage) CreateAuthRequest(ctx context.Context, req *oidc.AuthRequest, _ string) (op.AuthRequest, error) {
	if req.CodeChallenge == "" {
		return nil, oidc.ErrInvalidRequest().WithDescription("code_challenge is required (PKCE with S256)")
	}
	if req.CodeChallengeMethod != oidc.CodeChallengeMethodS256 {
		return nil, oidc.ErrInvalidRequest().WithDescription("code_challenge_method must be S256")
	}
	if req.ResponseType != oidc.ResponseTypeCode {
		return nil, oidc.ErrInvalidRequest().WithDescription("response_type must be code")
	}
	// 認可コードはクエリで返すだけにする（form_post や fragment は受け付けない）
	if req.ResponseMode != "" && req.ResponseMode != oidc.ResponseModeQuery {
		return nil, oidc.ErrInvalidRequest().WithDescription("response_mode must be query")
	}
	now := s.nowUTC()
	a := store.AuthRequest{
		ID:                  s.newID(),
		ClientID:            req.ClientID,
		RedirectURI:         req.RedirectURI,
		Scopes:              strings.Join(req.Scopes, " "),
		State:               req.State,
		Nonce:               req.Nonce,
		ResponseType:        string(req.ResponseType),
		ResponseMode:        string(req.ResponseMode),
		CodeChallenge:       req.CodeChallenge,
		CodeChallengeMethod: string(req.CodeChallengeMethod),
		Prompt:              strings.Join(req.Prompt, " "),
		MaxAge:              req.MaxAge,
		LoginHint:           req.LoginHint,
		CreatedAt:           now,
		ExpiresAt:           now.Add(AuthRequestTTL),
	}
	if len(a.State) > 2000 || len(a.Nonce) > 2000 || len(a.RedirectURI) > 2000 || len(a.Scopes) > 1000 || len(a.LoginHint) > 254 || len(a.CodeChallenge) > 128 {
		return nil, oidc.ErrInvalidRequest().WithDescription("request parameter too long")
	}
	if err := s.st.CreateAuthRequest(ctx, a); err != nil {
		return nil, err
	}
	return &AuthRequest{a}, nil
}

func (s *Storage) AuthRequestByID(ctx context.Context, id string) (op.AuthRequest, error) {
	a, err := s.st.GetAuthRequest(ctx, id, s.nowUTC())
	if err != nil {
		return nil, err
	}
	return &AuthRequest{a}, nil
}

func codeHash(code string) [32]byte { return sha256.Sum256([]byte(code)) }

// AuthRequestByCode はトークンの交換で、認可コードを使い済みにして認可リクエストを取り出す（span は oidc.code.exchange）。
func (s *Storage) AuthRequestByCode(ctx context.Context, code string) (_ op.AuthRequest, err error) {
	ctx, span := telemetry.StartSpan(ctx, "oidc.code.exchange")
	defer func() {
		if errors.Is(err, store.ErrNotFound) {
			telemetry.End(span, nil) // 使えないコード（期限切れ、使用済み）は呼び出し元が扱う結果
			return
		}
		telemetry.End(span, err)
	}()
	a, err := s.st.ConsumeAuthCode(ctx, codeHash(code), s.nowUTC())
	if err != nil {
		return nil, err
	}
	return &AuthRequest{a}, nil
}

func (s *Storage) SaveAuthCode(ctx context.Context, id, code string) error {
	return s.st.SaveAuthCode(ctx, id, codeHash(code), s.nowUTC().Add(AuthCodeTTL))
}

func (s *Storage) DeleteAuthRequest(ctx context.Context, id string) error {
	return s.st.DeleteAuthRequest(ctx, id)
}

// ---- トークン ----

// CreateAccessToken はアクセストークンの行を作る（span は oidc.access_token.create）。
// 利用側に返す OIDC のエラー（交換までの間にログアウトされた、未登録のクライアントなど）は span のエラーにしない。
func (s *Storage) CreateAccessToken(ctx context.Context, req op.TokenRequest) (_ string, _ time.Time, err error) {
	ctx, span := telemetry.StartSpan(ctx, "oidc.access_token.create")
	defer func() {
		var oe *oidc.Error
		if errors.As(err, &oe) {
			telemetry.End(span, nil)
			return
		}
		telemetry.End(span, err)
	}()
	ar, ok := req.(*AuthRequest)
	if !ok {
		return "", time.Time{}, oidc.ErrUnsupportedGrantType()
	}
	c, ok := s.clients.Get(ar.ClientID)
	if !ok {
		return "", time.Time{}, oidc.ErrInvalidClient()
	}
	now := s.nowUTC()
	t := store.AccessToken{
		ID: s.newID(), ClientID: ar.ClientID, UserID: ar.UserID, SessionID: ar.SessionID,
		Scopes: ar.Scopes, CreatedAt: now, ExpiresAt: now.Add(c.AccessTokenTTL),
	}
	if err := s.st.InsertAccessToken(ctx, t); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// コードの発行からトークンの交換までの間にログアウトされた
			return "", time.Time{}, oidc.ErrInvalidGrant().WithDescription("session ended")
		}
		return "", time.Time{}, err
	}
	return t.ID, t.ExpiresAt, nil
}

func (s *Storage) CreateAccessAndRefreshTokens(context.Context, op.TokenRequest, string) (string, string, time.Time, error) {
	return "", "", time.Time{}, oidc.ErrUnsupportedGrantType().WithDescription("refresh tokens are not supported")
}

func (s *Storage) TokenRequestByRefreshToken(context.Context, string) (op.RefreshTokenRequest, error) {
	return nil, oidc.ErrInvalidGrant().WithDescription("refresh tokens are not supported")
}

func (s *Storage) TerminateSession(context.Context, string, string) error { return nil }

// TerminateSessionFromRequest は end_session の処理を server に任せる。
func (s *Storage) TerminateSessionFromRequest(ctx context.Context, req *op.EndSessionRequest) (string, error) {
	if s.OnEndSession == nil {
		return req.RedirectURI, nil
	}
	return s.OnEndSession(ctx, req)
}

func (s *Storage) RevokeToken(ctx context.Context, tokenOrTokenID, _ string, clientID string) *oidc.Error {
	// 他のクライアントのトークンや未知のトークンは、RFC 7009 に従って成功として扱う（何もしない）
	if err := s.st.DeleteAccessToken(ctx, tokenOrTokenID, clientID); err != nil {
		s.log.Error("トークンの失効に失敗しました", "err", err)
		return oidc.ErrServerError()
	}
	return nil
}

func (s *Storage) GetRefreshTokenInfo(context.Context, string, string) (string, string, error) {
	return "", "", op.ErrInvalidRefreshToken
}

// ---- 鍵 ----

// SigningKey は署名に使う鍵を返す。計装が有効なときは、署名の計算を ctx の span の子（token.sign）にする鍵を返す
// （ライブラリは ID トークンを作るたびにこれを呼ぶ）。無効のときは鍵をそのまま返す。
func (s *Storage) SigningKey(ctx context.Context) (op.SigningKey, error) {
	k := s.keys.Signing()
	if !telemetry.Enabled() {
		return k, nil
	}
	return tracedSigningKey(ctx, k), nil
}
func (s *Storage) SignatureAlgorithms(context.Context) ([]jose.SignatureAlgorithm, error) {
	return []jose.SignatureAlgorithm{jose.RS256}, nil
}
func (s *Storage) KeySet(context.Context) ([]op.Key, error) { return s.keys.Public(), nil }

// ---- クライアント ----

func (s *Storage) GetClientByClientID(_ context.Context, id string) (op.Client, error) {
	c, ok := s.clients.Get(id)
	if !ok {
		return nil, fmt.Errorf("unknown client %q", id)
	}
	return client{c}, nil
}

func (s *Storage) AuthorizeClientIDSecret(_ context.Context, id, secret string) error {
	c, ok := s.clients.Get(id)
	// 長さの違いが時間に出ないよう、ハッシュどうしを比べる
	want := sha256.Sum256([]byte("x"))
	if ok {
		want = sha256.Sum256([]byte(c.Secret))
	}
	got := sha256.Sum256([]byte(secret))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 || !ok || secret == "" {
		return errors.New("invalid client credentials")
	}
	return nil
}

// ---- クレーム ----

// FillUserinfo は利用者の情報をスコープに応じて userinfo に詰める。
func FillUserinfo(info *oidc.UserInfo, u store.User, scopes []string) {
	info.Subject = u.ID
	for _, sc := range scopes {
		switch sc {
		case oidc.ScopeProfile:
			info.Name = u.DisplayName
		case oidc.ScopeEmail:
			info.Email = u.Email
			info.EmailVerified = oidc.Bool(u.EmailVerifiedAt != nil)
		case ScopeGroups:
			g := u.Groups
			if g == nil {
				g = []string{}
			}
			info.AppendClaims("groups", g)
		}
	}
}

func (s *Storage) SetUserinfoFromScopes(context.Context, *oidc.UserInfo, string, string, []string) error {
	return nil
}

// SetUserinfoFromRequest は ID トークンに入れるクレームを詰める（span は oidc.claims）。
func (s *Storage) SetUserinfoFromRequest(ctx context.Context, info *oidc.UserInfo, req op.IDTokenRequest, scopes []string) (err error) {
	ctx, span := telemetry.StartSpan(ctx, "oidc.claims")
	defer func() { telemetry.End(span, err) }()
	u, err := s.st.GetUserDetail(ctx, req.GetSubject())
	if err != nil {
		return err
	}
	FillUserinfo(info, u, scopes)
	return nil
}

// ErrTokenInactive はアクセストークンが失効・期限切れ、または持ち主が使えない状態のときに返す。
var ErrTokenInactive = errors.New("access token is not active")

// ActiveToken はアクセストークンが使えるかを確かめ、持ち主（グループ付き）を返す。DB への問い合わせは 2 回。
// span は oidc.access_token.verify。失効・期限切れ（ErrTokenInactive）は呼び出し元が扱う結果なのでエラーにしない。
func (s *Storage) ActiveToken(ctx context.Context, tokenID, subject string) (store.AccessToken, store.User, error) {
	ctx, span := telemetry.StartSpan(ctx, "oidc.access_token.verify")
	t, u, err := s.activeToken(ctx, tokenID, subject)
	if errors.Is(err, ErrTokenInactive) {
		telemetry.End(span, nil)
	} else {
		telemetry.End(span, err)
	}
	return t, u, err
}

func (s *Storage) activeToken(ctx context.Context, tokenID, subject string) (store.AccessToken, store.User, error) {
	t, u, err := s.st.GetActiveAccessToken(ctx, tokenID, subject, s.nowUTC())
	if errors.Is(err, store.ErrNotFound) {
		return t, u, ErrTokenInactive
	}
	if err != nil {
		return t, u, err
	}
	if u.Groups, err = s.st.UserGroups(ctx, u.ID); err != nil {
		return t, u, err
	}
	return t, u, nil
}

func (s *Storage) SetUserinfoFromToken(ctx context.Context, info *oidc.UserInfo, tokenID, subject, _ string) error {
	t, u, err := s.ActiveToken(ctx, tokenID, subject)
	if err != nil {
		return err
	}
	FillUserinfo(info, u, strings.Fields(t.Scopes))
	return nil
}

func (s *Storage) SetIntrospectionFromToken(context.Context, *oidc.IntrospectionResponse, string, string, string) error {
	return errors.New("introspection is not supported")
}

func (s *Storage) GetPrivateClaimsFromScopes(context.Context, string, string, []string) (map[string]any, error) {
	return nil, nil
}

func (s *Storage) GetKeyByIDAndClientID(context.Context, string, string) (*jose.JSONWebKey, error) {
	return nil, errors.New("jwt profile is not supported")
}

func (s *Storage) ValidateJWTProfileScopes(context.Context, string, []string) ([]string, error) {
	return nil, errors.New("jwt profile is not supported")
}

func (s *Storage) Health(ctx context.Context) error { return s.st.Ping(ctx) }
