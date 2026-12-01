// Package server は auth の HTTP 側をまとめる：画面（ログイン、登録、アカウント設定）、
// OIDC プロバイダー（zitadel/oidc）、パスキー（go-webauthn）、内部網向けの管理 API。
package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/oklog/ulid/v2"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/crypt"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/lockout"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/notify"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/oidcop"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/password"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// 既定の期限など。
const (
	DefaultSessionTTL     = 12 * time.Hour
	DefaultVerifyTokenTTL = 24 * time.Hour
	DefaultResetTokenTTL  = 1 * time.Hour
	// 同じ人へのメール（確認・再設定）を連続して送らない間隔
	DefaultMailThrottle = 1 * time.Minute
	// パスキーの追加・削除の前に求める本人確認の新しさ
	DefaultReauthWindow = 10 * time.Minute
	// 1 人が登録できるパスキーの数
	DefaultPasskeyLimit = 20
	// WebAuthn の手続き（challenge）の有効期間
	ceremonyTTL = 5 * time.Minute
	// メール送信の依頼を待つ上限
	backgroundTimeout = 30 * time.Second
	// maxBodyBytes はリクエスト本文（フォーム、JSON）の上限
	maxBodyBytes = 64 << 10
)

// Options は Server の設定。ゼロ値の項目には既定値を使う。
type Options struct {
	Store    *store.Store
	Hasher   *password.Hasher
	Notifier notify.Sender
	Clients  *clients.Registry
	Keys     *oidcop.KeySet
	// AdminAPIToken は管理 API が受け付ける Bearer（ADMIN_API_TOKEN）。notifier 用の INTERNAL_API_TOKEN とは分ける。
	AdminAPIToken string
	// Issuer は PUBLIC_URL（末尾のスラッシュなし）。
	Issuer           string
	BrandName        string
	DefaultReturnURL string
	CookieSecure     bool
	// Keyring は MASTER_KEY。アクセストークンの暗号化、CSRF、署名付きの Cookie の鍵を用途ごとに導く。
	Keyring *crypt.Keyring
	// AdminGroup は BOOTSTRAP_ADMIN_GROUPS の先頭。管理 API でこのグループの有効な最後の 1 人を外せないようにする。
	AdminGroup string
	// TrustedProxies からの接続のときだけ X-Forwarded-For を信じる。
	TrustedProxies []netip.Prefix
	// RateLimits は公開側の未認証の経路の回数の上限。Window が 0 なら既定値。
	RateLimits config.RateLimits
	Logger     *slog.Logger

	Now            func() time.Time
	NewID          func() string
	Lockout        lockout.Policy
	SessionTTL     time.Duration
	VerifyTokenTTL time.Duration
	ResetTokenTTL  time.Duration
	MailThrottle   time.Duration
	ReauthWindow   time.Duration
	PasskeyLimit   int
}

// Server は auth の HTTP ハンドラー。
type Server struct {
	opts     Options
	st       *store.Store
	log      *slog.Logger
	mux      *http.ServeMux // 公開側（:8080）
	adminMux *http.ServeMux // 内部網向け（ADMIN_LISTEN_ADDR）
	issuer   *url.URL
	storage  *oidcop.Storage
	provider *op.Provider
	wa       *webauthn.WebAuthn
	ui       *ui

	csrfKey       []byte
	sealKey       []byte
	sessionCookie string
	csrfCookie    string
	flashCookie   string
	resetCookie   string
	verifyCookie  string

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bg       sync.WaitGroup
}

// New は Server を作る。
func New(o Options) (*Server, error) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.NewID == nil {
		o.NewID = func() string { return ulid.Make().String() }
	}
	if o.Lockout.MaxFailures == 0 {
		o.Lockout = lockout.Default
	}
	if o.SessionTTL == 0 {
		o.SessionTTL = DefaultSessionTTL
	}
	if o.VerifyTokenTTL == 0 {
		o.VerifyTokenTTL = DefaultVerifyTokenTTL
	}
	if o.ResetTokenTTL == 0 {
		o.ResetTokenTTL = DefaultResetTokenTTL
	}
	if o.MailThrottle == 0 {
		o.MailThrottle = DefaultMailThrottle
	}
	if o.ReauthWindow == 0 {
		o.ReauthWindow = DefaultReauthWindow
	}
	if o.PasskeyLimit == 0 {
		o.PasskeyLimit = DefaultPasskeyLimit
	}
	if o.BrandName == "" {
		o.BrandName = config.DefaultBrandName
	}
	if o.RateLimits.Window == 0 {
		o.RateLimits = config.DefaultRateLimits
	}
	if o.Keyring == nil {
		return nil, errors.New("Keyring（MASTER_KEY）を指定してください")
	}
	o.Issuer = strings.TrimRight(o.Issuer, "/")
	iss, err := url.Parse(o.Issuer)
	if err != nil || (iss.Scheme != "http" && iss.Scheme != "https") || iss.Host == "" {
		return nil, fmt.Errorf("issuer が正しくありません: %q", o.Issuer)
	}

	s := &Server{opts: o, st: o.Store, log: o.Logger, mux: http.NewServeMux(), adminMux: http.NewServeMux(), issuer: iss}
	// 用途ごとに別の鍵を導く（同じ鍵を AES と HMAC の両方に使わない）
	s.csrfKey = o.Keyring.Key(crypt.InfoCSRF)
	s.sealKey = o.Keyring.Key(crypt.InfoSealedCke)
	// COOKIE_SECURE のときは __Host- を付ける。Secure・Path=/・Domain なしでしか設定できなくなり、
	// 同じ登録ドメインの別のサブドメイン（テナントの NetBox など）から上書きされない
	prefix := ""
	if o.CookieSecure {
		prefix = "__Host-"
	}
	s.sessionCookie, s.csrfCookie, s.flashCookie = prefix+"iid_session", prefix+"iid_csrf", prefix+"iid_flash"
	s.resetCookie, s.verifyCookie = prefix+"iid_reset", prefix+"iid_verify"

	s.storage = oidcop.NewStorage(o.Store, o.Clients, o.Keys, s.now, o.NewID, o.Logger)
	s.storage.OnEndSession = s.onEndSession
	s.provider, err = oidcop.NewProvider(s.storage, o.Issuer, o.Keyring.Key32(crypt.InfoOPCrypto), iss.Scheme == "http")
	if err != nil {
		return nil, fmt.Errorf("OIDC プロバイダーを作れません: %w", err)
	}

	// RP ID は公開ホスト名。あとから変えると登録済みのパスキーが使えなくなる
	s.wa, err = webauthn.New(&webauthn.Config{
		RPID:          iss.Hostname(),
		RPDisplayName: o.BrandName,
		RPOrigins:     []string{iss.Scheme + "://" + iss.Host},
	})
	if err != nil {
		return nil, fmt.Errorf("WebAuthn の設定が正しくありません: %w", err)
	}

	s.ui, err = newUI(o.BrandName)
	if err != nil {
		return nil, err
	}
	s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	s.routes()
	return s, nil
}

// now は現在時刻を返す。MySQL の DATETIME(6) は端数を丸めるため、マイクロ秒に切り捨てておく。
func (s *Server) now() time.Time { return s.opts.Now().UTC().Truncate(time.Microsecond) }

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /healthz", s.handleHealthz)
	m.Handle("GET /static/", s.ui.staticHandler())

	// 画面
	m.HandleFunc("GET /{$}", s.handleHome)
	m.HandleFunc("GET /login", s.handleLoginPage)
	m.HandleFunc("POST /login", s.form(s.limitIP(scopeLogin, s.opts.RateLimits.LoginPerIP, s.handleLogin)))
	m.HandleFunc("GET /signup", s.handleSignupPage)
	m.HandleFunc("POST /signup", s.form(s.limitIP(scopeMail, s.opts.RateLimits.MailPerIP, s.handleSignup)))
	m.HandleFunc("GET /verify", s.handleVerify)
	m.HandleFunc("GET /verify/resend", s.handleResendPage)
	m.HandleFunc("POST /verify/resend", s.form(s.limitIP(scopeMail, s.opts.RateLimits.MailPerIP, s.handleResend)))
	m.HandleFunc("GET /forgot", s.handleForgotPage)
	m.HandleFunc("POST /forgot", s.form(s.limitIP(scopeMail, s.opts.RateLimits.MailPerIP, s.handleForgot)))
	m.HandleFunc("GET /reset", s.handleResetPage)
	m.HandleFunc("POST /reset", s.form(s.handleReset))
	m.HandleFunc("GET /account", s.handleAccount)
	m.HandleFunc("POST /account/profile", s.form(s.handleProfile))
	m.HandleFunc("POST /account/password", s.form(s.handlePassword))
	m.HandleFunc("POST /account/passkeys/{id}/rename", s.form(s.handlePasskeyRename))
	m.HandleFunc("POST /account/passkeys/{id}/delete", s.form(s.handlePasskeyDelete))
	m.HandleFunc("GET /reauth", s.handleReauthPage)
	m.HandleFunc("POST /reauth", s.form(s.handleReauth))
	m.HandleFunc("GET /logout", s.handleLogoutPage)
	m.HandleFunc("POST /logout", s.form(s.handleLogout))
	m.HandleFunc("GET /logged-out", s.handleLoggedOut)

	// パスキー（JSON）
	m.HandleFunc("POST /passkeys/login/begin", s.jsonAPI(s.limitIP(scopePasskeyLogin, s.opts.RateLimits.LoginPerIP, s.handlePasskeyLoginBegin)))
	m.HandleFunc("POST /passkeys/login/finish", s.jsonAPI(s.handlePasskeyLoginFinish))
	m.HandleFunc("POST /passkeys/register/begin", s.jsonAPI(s.handlePasskeyRegisterBegin))
	m.HandleFunc("POST /passkeys/register/finish", s.jsonAPI(s.handlePasskeyRegisterFinish))
	m.HandleFunc("POST /passkeys/reauth/begin", s.jsonAPI(s.handlePasskeyReauthBegin))
	m.HandleFunc("POST /passkeys/reauth/finish", s.jsonAPI(s.handlePasskeyReauthFinish))

	// OIDC。ライブラリのハンドラーの前に、画面で知らせたい検査と、セッションとの結び付けを挟む
	m.HandleFunc("GET /.well-known/openid-configuration", s.handleDiscovery)
	m.HandleFunc("/authorize", s.limitIP(scopeAuthorize, s.opts.RateLimits.AuthorizePerIP, maxBody(oauthMaxBody, http.HandlerFunc(s.handleAuthorize))))
	m.HandleFunc("GET /authorize/callback", s.handleAuthorizeCallback)
	m.Handle("POST /oauth/token", noStore(maxBody(oauthMaxBody, s.provider)))
	m.Handle("/userinfo", maxBody(oauthMaxBody, http.HandlerFunc(s.handleUserinfo)))
	m.Handle("GET /keys", s.provider)
	m.Handle("POST /revoke", maxBody(oauthMaxBody, s.provider))
	m.Handle("/end_session", maxBody(oauthMaxBody, http.HandlerFunc(s.handleEndSession)))

	// 管理 API（内部網向け）。公開側とは別の待ち受けに載せ、公開側では 404 にする
	a := s.adminMux
	a.HandleFunc("GET /healthz", s.handleHealthz)
	a.HandleFunc("GET /readyz", s.handleReadyz)
	a.HandleFunc("GET /v1/users", s.admin(s.handleListUsers))
	a.HandleFunc("GET /v1/users/{id}", s.admin(s.handleGetUser))
	a.HandleFunc("PATCH /v1/users/{id}", s.admin(s.handlePatchUser))
	a.HandleFunc("PUT /v1/users/{id}/groups", s.admin(s.handlePutGroups))
}

// oauthMaxBody は、OIDC の入口（ライブラリに渡すもの）が読む本文の上限。
const oauthMaxBody = 64 << 10

// maxBody は本文を n バイトまでにする。超えたら 413 を返し、次のハンドラーを呼ばない
// （ライブラリにそのまま渡すと、読めなかった理由が分からない 400 になるため、先に読み切って確かめる）。
func maxBody(n int64, next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		if r.ContentLength > n {
			writeBodyTooLarge(w)
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, n+1))
		if err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "本文を読めません")
			return
		}
		if int64(len(b)) > n {
			writeBodyTooLarge(w)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.ContentLength = int64(len(b))
		next.ServeHTTP(w, r)
	}
}

func writeBodyTooLarge(w http.ResponseWriter) {
	writeOAuthError(w, http.StatusRequestEntityTooLarge, "invalid_request", "本文が大きすぎます")
}

// writeOAuthError は OAuth の形のエラー（RFC 6749 5.2）を返す。
func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": desc})
}

// noStore は応答をキャッシュさせない（トークンの応答など）。
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		next.ServeHTTP(w, r)
	})
}

// Handler は公開側（画面と OIDC）の HTTP ハンドラーを返す。
func (s *Server) Handler() http.Handler {
	// span を作らない要求：ヘルスチェック、静的ファイル、どの経路にも合わない要求
	// 外から要求を受ける入口なので、届いた traceparent は使わない
	return telemetry.PublicHTTPHandler(s.mux, s.logRequests("public", s.recoverPanic(s.baseHeaders(http.HandlerFunc(s.dispatch)))),
		telemetry.SkipPatterns("GET /healthz", "GET /static/"))
}

// AdminHandler は内部網向け（管理 API と /readyz）の HTTP ハンドラーを返す。
func (s *Server) AdminHandler() http.Handler {
	return telemetry.HTTPHandler(s.adminMux, s.logRequests("admin", s.recoverPanic(http.HandlerFunc(s.dispatchAdmin))),
		telemetry.SkipPatterns("GET /healthz", "GET /readyz"))
}

// unmatchedStatus は ServeMux に該当がないときの状態コード（404 か 405）と Allow を返す。
func unmatchedStatus(mux *http.ServeMux, w http.ResponseWriter, r *http.Request) int {
	h, _ := mux.Handler(r)
	rec := &statusRecorder{header: http.Header{}}
	h.ServeHTTP(rec, r)
	if allow := rec.header.Get("Allow"); allow != "" {
		w.Header().Set("Allow", allow)
	}
	if rec.status == http.StatusMethodNotAllowed {
		return http.StatusMethodNotAllowed
	}
	return http.StatusNotFound
}

// dispatch はルーティングし、該当なし（404）とメソッド違い（405）を、/v1/ には JSON、画面には HTML で返す。
func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	if _, pattern := s.mux.Handler(r); pattern != "" {
		s.mux.ServeHTTP(w, r)
		return
	}
	status := unmatchedStatus(s.mux, w, r)
	if strings.HasPrefix(r.URL.Path, "/v1/") {
		writeUnmatched(w, status)
		return
	}
	s.renderError(w, r, status)
}

// dispatchAdmin は管理 API のルーティング。該当なしも JSON で返す。
func (s *Server) dispatchAdmin(w http.ResponseWriter, r *http.Request) {
	if _, pattern := s.adminMux.Handler(r); pattern != "" {
		s.adminMux.ServeHTTP(w, r)
		return
	}
	writeUnmatched(w, unmatchedStatus(s.adminMux, w, r))
}

func writeUnmatched(w http.ResponseWriter, status int) {
	if status == http.StatusMethodNotAllowed {
		writeError(w, status, "method_not_allowed", "このメソッドは使えません", nil)
		return
	}
	writeError(w, status, "not_found", "見つかりません", nil)
}

// statusRecorder は ServeMux の既定の 404/405 の応答から状態コードだけを拾う。
type statusRecorder struct {
	header http.Header
	status int
}

func (r *statusRecorder) Header() http.Header         { return r.header }
func (r *statusRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *statusRecorder) WriteHeader(code int)        { r.status = code }

// baseHeaders はすべての応答に付けるヘッダー。画面の CSP は描画するときに付ける。
func (s *Server) baseHeaders(next http.Handler) http.Handler {
	hsts := s.issuer.Scheme == "https"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		// no-referrer にするとフォームの送信で Origin が null になり、CSRF の検査で弾いてしまう。
		// same-origin なら、外のサイト（利用側を含む）へは Referer を送らない
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		if hsts {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	want := []byte(s.opts.AdminAPIToken)
	return func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || len(want) == 0 || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="auth-admin"`)
			writeError(w, http.StatusUnauthorized, "unauthorized", "内部 API のトークンが正しくありません", nil)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		next(w, r)
	}
}

func (s *Server) recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.ErrorContext(r.Context(), "panic", "panic", v, "method", r.Method, "pattern", r.Pattern)
				if strings.HasPrefix(r.URL.Path, "/v1/") {
					writeError(w, http.StatusInternalServerError, "internal_error", internalErrorMessage, nil)
					return
				}
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type loggingWriter struct {
	http.ResponseWriter
	status int
}

func (w *loggingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *loggingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *loggingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// logRequests はリクエストを記録する。URL にはトークンが入ることがあるため、ルーティングのパターンだけを記録する。
func (s *Server) logRequests(listener string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		lw := &loggingWriter{ResponseWriter: w}
		next.ServeHTTP(lw, r)
		level := slog.LevelInfo
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || strings.HasPrefix(r.URL.Path, "/static/") {
			level = slog.LevelDebug
		}
		pattern := r.Pattern
		if pattern == "" {
			pattern = "(unmatched)"
		}
		s.log.Log(r.Context(), level, "request", "listener", listener,
			"method", r.Method, "pattern", pattern, "status", lw.status,
			"duration_ms", time.Since(start).Milliseconds(), "remote", s.clientIP(r))
	})
}

// clientIP は接続元の IP アドレス。直接の接続元が TRUSTED_PROXIES に入っているときだけ、
// X-Forwarded-For を右端からたどり、信頼するプロキシーでない最初のアドレスを使う
// （左側は利用者が自由に書けるので、信頼するプロキシーが書いた右側だけを見る）。
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	remote, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	remote = remote.Unmap()
	if !s.trustedProxy(remote) {
		return remote.String()
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		a = a.Unmap()
		if s.trustedProxy(a) && i > 0 {
			continue
		}
		return a.String()
	}
	return remote.String()
}

func (s *Server) trustedProxy(a netip.Addr) bool {
	for _, p := range s.opts.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.st.Ping(ctx); err != nil {
		s.log.Warn("readyz: DB に接続できません", "err", err)
		writeError(w, http.StatusServiceUnavailable, "not_ready", "DB に接続できません", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// background は応答を返したあとに続ける処理を動かす。Shutdown で終わるのを待つ。
func (s *Server) background(name string, fn func(ctx context.Context) error) {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		ctx, cancel := context.WithTimeout(s.bgCtx, backgroundTimeout)
		defer cancel()
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic（バックグラウンド処理）", "task", name, "panic", v)
			}
		}()
		if err := fn(ctx); err != nil {
			s.log.Error("バックグラウンド処理に失敗しました", "task", name, "err", err)
		}
	}()
}

// Shutdown はバックグラウンド処理が終わるのを ctx の期限まで待ち、期限を過ぎたら打ち切る。
func (s *Server) Shutdown(ctx context.Context) {
	done := make(chan struct{})
	go func() { s.bg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		s.bgCancel()
		<-done
	}
	s.bgCancel()
}

// WaitBackground はバックグラウンド処理がすべて終わるまで待つ（テスト用）。
func (s *Server) WaitBackground() { s.bg.Wait() }
