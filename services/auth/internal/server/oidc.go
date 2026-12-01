package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/oidcop"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// bufferedWriter はライブラリの応答をいったん受け止める。エラーの応答を画面に差し替えるために使う。
type bufferedWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newBufferedWriter() *bufferedWriter { return &bufferedWriter{header: http.Header{}} }

func (b *bufferedWriter) Header() http.Header { return b.header }
func (b *bufferedWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}
func (b *bufferedWriter) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
}

func (b *bufferedWriter) flush(w http.ResponseWriter) {
	for k, v := range b.header {
		w.Header()[k] = v
	}
	if b.status == 0 {
		b.status = http.StatusOK
	}
	w.WriteHeader(b.status)
	_, _ = w.Write(b.body.Bytes())
}

// isRedirect は応答が転送かを返す。
func (b *bufferedWriter) isRedirect() bool {
	return b.status >= 300 && b.status < 400 && b.header.Get("Location") != ""
}

// renderOIDCError は利用側に戻せない OIDC のエラーを画面で知らせる。detail はライブラリの説明（英語）。
func (s *Server) renderOIDCError(w http.ResponseWriter, r *http.Request, status int, title, body, code, detail string) {
	m := Message{Code: code, Body: []string{body}}
	if detail != "" {
		m.Detail = detail
	}
	if s.opts.DefaultReturnURL != "" {
		m.Links = []Link{{Href: s.opts.DefaultReturnURL, Label: "サービスに戻る"}}
	}
	s.renderMessage(w, r, status, title, m, nil)
}

// handleAuthorize は認可リクエストを受ける。利用側に戻せない誤り（未登録のクライアント、登録されていない戻り先）は
// この画面で知らせ、それ以外はライブラリに任せる。
func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		s.renderError(w, r, http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest)
		return
	}
	clientID, redirectURI := r.Form.Get("client_id"), r.Form.Get("redirect_uri")
	if clientID != "" {
		c, ok := s.opts.Clients.Get(clientID)
		if !ok {
			s.log.Info("未登録のクライアントからの認可リクエスト", "client_id", truncate(clientID, 128))
			s.renderOIDCError(w, r, http.StatusBadRequest, "ログインを始められませんでした",
				"リンク元のサービスが、このログインの仕組みに登録されていません。サービスの管理者にお知らせください。", "unknown_client", "")
			return
		}
		if redirectURI != "" {
			registered := false
			for _, u := range c.RedirectURIs {
				if u == redirectURI {
					registered = true
				}
			}
			if !registered {
				s.log.Info("登録されていない redirect_uri", "client_id", c.ID)
				s.renderOIDCError(w, r, http.StatusBadRequest, "ログインを始められませんでした",
					"ログインのあとに戻る先の URL が、"+c.Name+" の設定に登録されていません。サービスの管理者にお知らせください。", "redirect_uri_mismatch", "")
				return
			}
		}
	}
	// 認可コードはクエリで返すだけにする。form_post などでは利用側へ戻さず、この画面で知らせる
	if rm := r.Form.Get("response_mode"); rm != "" && rm != string(oidc.ResponseModeQuery) {
		s.log.Info("対応していない response_mode", "client_id", truncate(clientID, 128), "response_mode", truncate(rm, 32))
		s.renderOIDCError(w, r, http.StatusBadRequest, "ログインを始められませんでした",
			"リンク元のサービスからの要求に誤りがあります（response_mode は query だけに対応しています）。サービスの管理者にお知らせください。",
			"unsupported_response_mode", "")
		return
	}
	bw := newBufferedWriter()
	// ライブラリの処理（要求の検証と、認可リクエストの保存）を span にする。ライブラリは no_otel で span を作らない
	ctx, span := telemetry.StartSpan(r.Context(), "oidc.authorize")
	s.provider.ServeHTTP(bw, withContext(r, ctx))
	span.End() // 要求の誤り（4xx）は利用側の誤りなので、span はエラーにしない
	if bw.status >= 400 && !bw.isRedirect() {
		s.renderOIDCError(w, r, http.StatusBadRequest, "ログインを始められませんでした",
			"リンク元のサービスからの要求に誤りがあります。サービスの管理者にお知らせください。", "invalid_request",
			strings.TrimSpace(bw.body.String()))
		return
	}
	bw.flush(w)
}

// handleAuthorizeCallback は、ログインを済ませたブラウザーと認可リクエストが同じセッションかを確かめてから、
// ライブラリに認可コードを発行させる。
func (s *Server) handleAuthorizeCallback(w http.ResponseWriter, r *http.Request) {
	a, err := s.st.GetAuthRequest(r.Context(), r.URL.Query().Get("id"), s.now())
	if errors.Is(err, store.ErrNotFound) {
		s.renderAuthRequestExpired(w, r)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	se, _, ok, err := s.currentSession(r)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if !ok || !a.Done || a.SessionID != se.ID {
		if ok || a.Done {
			s.log.Info("認可リクエストとセッションが一致しません", "auth_request", a.ID)
		}
		// ログインからやり直してもらう
		redirect(w, r, oidcop.LoginURL(a.ID))
		return
	}
	bw := newBufferedWriter()
	// ライブラリの処理（認可コードの発行と保存）を span にする
	ctx, span := telemetry.StartSpan(r.Context(), "oidc.authorize.callback")
	op.AuthorizeCallback(bw, r.WithContext(op.ContextWithIssuer(ctx, s.opts.Issuer)), s.provider)
	span.End()
	if bw.status >= 400 && !bw.isRedirect() {
		s.renderOIDCError(w, r, http.StatusBadRequest, "ログインを続けられませんでした",
			"利用していたサービスの画面から、もう一度ログインしてください。", "callback_failed", strings.TrimSpace(bw.body.String()))
		return
	}
	bw.flush(w)
}

func writeBearerError(w http.ResponseWriter, code, desc string) {
	w.Header().Set("WWW-Authenticate", `Bearer error="`+code+`", error_description="`+desc+`"`)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"` + code + `","error_description":"` + desc + `"}`))
}

// handleUserinfo はアクセストークンが失効していないかを確かめ、持ち主の情報をスコープに応じて返す。
// 失効・期限切れ・持ち主の無効化はどれも 401（invalid_token）にする。DB への問い合わせは 2 回
// （トークンと持ち主、グループ）。応答はキャッシュさせない。
func (s *Server) handleUserinfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "このメソッドは使えません", nil)
		return
	}
	tok, err := op.ParseUserinfoRequest(r, s.provider.Decoder())
	if err != nil || tok == "" {
		writeBearerError(w, "invalid_request", "access token missing")
		return
	}
	// アクセストークンは「id:sub」をライブラリの鍵で暗号化したもの（CreateAccessToken を参照）
	plain, err := s.provider.Crypto().Decrypt(tok)
	if err != nil {
		writeBearerError(w, "invalid_token", "access token invalid")
		return
	}
	id, sub, found := strings.Cut(plain, ":")
	if !found {
		writeBearerError(w, "invalid_token", "access token invalid")
		return
	}
	t, u, err := s.storage.ActiveToken(r.Context(), id, sub)
	if err != nil {
		if errors.Is(err, oidcop.ErrTokenInactive) {
			writeBearerError(w, "invalid_token", "access token is not active")
			return
		}
		s.log.ErrorContext(r.Context(), "userinfo: トークンを確かめられません", "err", err)
		writeError(w, http.StatusInternalServerError, "server_error", internalErrorMessage, nil)
		return
	}
	info := new(oidc.UserInfo)
	oidcop.FillUserinfo(info, u, strings.Fields(t.Scopes))
	writeJSON(w, http.StatusOK, info)
}

// handleDiscovery は discovery を返す。ライブラリの既定から、提供しない機能（implicit、introspection など）を除く。
func (s *Server) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	ctx := op.ContextWithIssuer(r.Context(), s.opts.Issuer)
	cfg := op.CreateDiscoveryConfig(ctx, s.provider, s.storage)
	cfg.IntrospectionEndpoint = ""
	cfg.IntrospectionEndpointAuthMethodsSupported = nil
	cfg.IntrospectionEndpointAuthSigningAlgValuesSupported = nil
	cfg.DeviceAuthorizationEndpoint = ""
	cfg.CheckSessionIframe = ""
	cfg.ResponseTypesSupported = []string{string(oidc.ResponseTypeCode)}
	cfg.ResponseModesSupported = []string{"query"}
	cfg.GrantTypesSupported = []oidc.GrantType{oidc.GrantTypeCode}
	cfg.CodeChallengeMethodsSupported = []oidc.CodeChallengeMethod{oidc.CodeChallengeMethodS256}
	cfg.RequestObjectSigningAlgValuesSupported = nil
	cfg.RequestParameterSupported = false
	// クライアントはすべて機密クライアントなので、認証なし（none）は載せない
	methods := cfg.TokenEndpointAuthMethodsSupported[:0:0]
	for _, m := range cfg.TokenEndpointAuthMethodsSupported {
		if m != oidc.AuthMethodNone {
			methods = append(methods, m)
		}
	}
	cfg.TokenEndpointAuthMethodsSupported = methods
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeRawJSON(w, cfg)
}

// ---- end_session ----

type endSessionKey struct{}

// endSessionState は end_session の処理の中で、ブラウザーのセッションとその後始末を受け渡す。
type endSessionState struct {
	session    *store.Session
	terminated bool
}

// onEndSession は end_session の要求を処理する。id_token_hint が有効で、いまのセッションの持ち主と同じなら
// その場でログアウトする。ヒントがなければ、意図しないログアウトを防ぐため確認の画面を挟む。
func (s *Server) onEndSession(ctx context.Context, req *op.EndSessionRequest) (string, error) {
	es, _ := ctx.Value(endSessionKey{}).(*endSessionState)
	if es == nil || es.session == nil {
		return req.RedirectURI, nil
	}
	if req.IDTokenHintClaims != nil {
		if req.UserID == es.session.UserID {
			if err := s.st.DeleteSession(ctx, es.session.ID); err != nil {
				return "", oidc.ErrServerError().WithParent(err)
			}
			es.terminated = true
			s.log.Info("end_session でログアウトしました", "user_id", req.UserID, "client_id", req.ClientID)
		}
		return req.RedirectURI, nil
	}
	return "/logout?rp=" + url.QueryEscape(req.RedirectURI), nil
}

func (s *Server) handleEndSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		s.renderError(w, r, http.StatusMethodNotAllowed)
		return
	}
	es := &endSessionState{}
	se, _, ok, err := s.currentSession(r)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if ok {
		es.session = &se
	}
	bw := newBufferedWriter()
	s.provider.ServeHTTP(bw, r.WithContext(context.WithValue(r.Context(), endSessionKey{}, es)))
	if bw.status >= 400 && !bw.isRedirect() {
		s.renderMessage(w, r, http.StatusBadRequest, "ログアウトの要求を処理できませんでした", Message{
			Code:   "end_session_failed",
			Body:   []string{"リンク元のサービスからの要求に誤りがあります。ログアウトするには、ログアウトの画面から操作してください。"},
			Detail: strings.TrimSpace(bw.body.String()),
			Links:  []Link{{Href: "/logout", Label: "ログアウトの画面へ"}},
		}, nil)
		return
	}
	if es.terminated {
		s.clearCookie(w, s.sessionCookie)
	}
	bw.flush(w)
}
