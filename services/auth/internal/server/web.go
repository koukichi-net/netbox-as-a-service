package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/token"
)

const (
	maxIPLen        = 45
	maxUserAgentLen = 512
	csrfCookieTTL   = 12 * time.Hour
)

// truncate は文字の途中で切らないように、最大 n バイトに切り詰める。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func (s *Server) cookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.opts.CookieSecure, SameSite: http.SameSiteLaxMode,
	}
}

func (s *Server) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, s.cookie(name, "", -1))
}

// ---- ログインセッション ----

// currentSession は Cookie のセッションと持ち主を返す。ログインしていなければ ok は false。
func (s *Server) currentSession(r *http.Request) (store.Session, store.User, bool, error) {
	c, err := r.Cookie(s.sessionCookie)
	if err != nil {
		return store.Session{}, store.User{}, false, nil
	}
	h, err := token.Hash(c.Value)
	if err != nil {
		return store.Session{}, store.User{}, false, nil
	}
	se, u, err := s.st.GetSession(r.Context(), h, s.now())
	if errors.Is(err, store.ErrNotFound) {
		return store.Session{}, store.User{}, false, nil
	}
	if err != nil {
		return store.Session{}, store.User{}, false, err
	}
	return se, u, true, nil
}

// startSession は新しいログインセッションを作って Cookie に入れる。前のセッションがあれば消す。
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u store.User, amr string) (store.Session, error) {
	if old, _, ok, err := s.currentSession(r); err == nil && ok {
		if err := s.st.DeleteSession(r.Context(), old.ID); err != nil {
			s.log.Warn("前のセッションを消せませんでした", "err", err)
		}
	}
	tok, h, err := token.New()
	if err != nil {
		return store.Session{}, err
	}
	now := s.now()
	se := store.Session{
		ID: s.opts.NewID(), TokenHash: h, UserID: u.ID, AMR: amr, AuthTime: now, VerifiedAt: now,
		IP: truncate(s.clientIP(r), maxIPLen), UserAgent: truncate(r.UserAgent(), maxUserAgentLen),
		CreatedAt: now, ExpiresAt: now.Add(s.opts.SessionTTL),
	}
	if err := s.st.CreateSession(r.Context(), se); err != nil {
		return store.Session{}, err
	}
	http.SetCookie(w, s.cookie(s.sessionCookie, tok, int(s.opts.SessionTTL.Seconds())))
	return se, nil
}

func (s *Server) recentlyVerified(se store.Session) bool {
	return s.now().Sub(se.VerifiedAt) <= s.opts.ReauthWindow
}

// ---- CSRF ----

func (s *Server) csrfMAC(v string) string {
	m := hmac.New(sha256.New, s.csrfKey)
	m.Write([]byte(v))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func randomString(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// csrfToken はフォームに入れる CSRF トークンを返す。元になる Cookie がなければ発行する。
func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(s.csrfCookie); err == nil && len(c.Value) >= 32 && len(c.Value) <= 64 {
		return s.csrfMAC(c.Value)
	}
	v := randomString(32)
	http.SetCookie(w, s.cookie(s.csrfCookie, v, int(csrfCookieTTL.Seconds())))
	// 同じリクエストの中で続けて呼ばれても同じ値になるようにする
	r.AddCookie(&http.Cookie{Name: s.csrfCookie, Value: v})
	return s.csrfMAC(v)
}

// checkCSRF は送られた CSRF トークンを確かめる。Origin が付いていれば自分のオリジンかも確かめる。
func (s *Server) checkCSRF(r *http.Request, got string) bool {
	if o := r.Header.Get("Origin"); o != "" && o != s.issuer.Scheme+"://"+s.issuer.Host {
		return false
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	c, err := r.Cookie(s.csrfCookie)
	if err != nil || len(c.Value) < 32 || got == "" {
		return false
	}
	return hmac.Equal([]byte(s.csrfMAC(c.Value)), []byte(got))
}

// form は POST のフォームを読み、CSRF を確かめてからハンドラーを呼ぶ。
func (s *Server) form(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		if err := r.ParseForm(); err != nil {
			s.renderError(w, r, http.StatusBadRequest)
			return
		}
		if !s.checkCSRF(r, r.PostFormValue("csrf")) {
			s.log.Info("CSRF の検査に失敗しました", "pattern", r.Pattern)
			s.renderError(w, r, http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// jsonAPI は画面から呼ぶ JSON の API。X-CSRF-Token を確かめる。
func (s *Server) jsonAPI(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type は application/json にしてください", nil)
			return
		}
		if !s.checkCSRF(r, r.Header.Get("X-CSRF-Token")) {
			writeError(w, http.StatusForbidden, "csrf_failed", "画面を開き直してから、もう一度お試しください。", nil)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		next(w, r)
	}
}

// ---- 署名付きの短い Cookie ----

// seal は値に HMAC を付けて Cookie に入れられる形にする。改ざんされた値は unseal で弾く。
func (s *Server) seal(purpose, v string) string {
	m := hmac.New(sha256.New, s.sealKey)
	m.Write([]byte(purpose + "\x00" + v))
	return base64.RawURLEncoding.EncodeToString([]byte(v)) + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) unseal(purpose, sealed string) (string, bool) {
	enc, mac, ok := strings.Cut(sealed, ".")
	if !ok {
		return "", false
	}
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return "", false
	}
	if !hmac.Equal([]byte(s.seal(purpose, string(b))), []byte(enc+"."+mac)) {
		return "", false
	}
	return string(b), true
}

func (s *Server) readSealed(r *http.Request, name, purpose string) (string, bool) {
	c, err := r.Cookie(name)
	if err != nil {
		return "", false
	}
	return s.unseal(purpose, c.Value)
}

// noReferrer はトークンを URL に含む応答に付ける。
func noReferrer(w http.ResponseWriter) { w.Header().Set("Referrer-Policy", "no-referrer") }

// ---- 知らせ ----

func (s *Server) setFlash(w http.ResponseWriter, code string) {
	http.SetCookie(w, s.cookie(s.flashCookie, code, 60))
}

func (s *Server) popFlash(w http.ResponseWriter, r *http.Request) *Flash {
	c, err := r.Cookie(s.flashCookie)
	if err != nil {
		return nil
	}
	s.clearCookie(w, s.flashCookie)
	f, ok := flashTexts[c.Value]
	if !ok {
		return nil
	}
	f.Code = c.Value
	return &f
}

// ---- 描画 ----

// newPage は共通の値を詰めた Page を作る。
func (s *Server) newPage(w http.ResponseWriter, r *http.Request, title, nav string, viewer *store.User) *Page {
	return &Page{
		Title:  title,
		Nav:    nav,
		Viewer: viewer,
		Homes:  s.homeLinks(viewer),
		CSRF:   s.csrfToken(w, r),
		Flash:  s.popFlash(w, r),
		Form:   NewForm(),
	}
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, name string, p *Page) {
	if err := s.ui.render(r.Context(), w, status, name, p); err != nil {
		s.log.Error("画面を描画できません", "name", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// homeLinks は、アカウントの画面に出す「サービスに戻る」のリンクを返す（home_url のあるクライアント）。
// グループで絞っているサービスは出さない（入口の URL を、入れない人に見せないため）。
func (s *Server) homeLinks(viewer *store.User) []Link {
	if viewer == nil || s.opts.Clients == nil {
		return nil
	}
	var out []Link
	for _, c := range s.opts.Clients.All() {
		if c.HomeURL != "" && c.RequiredGroup == "" {
			out = append(out, Link{Href: c.HomeURL, Label: c.Name + " に戻る"})
		}
	}
	return out
}

// Link は画面のボタンのリンク。
type Link struct {
	Href  string
	Label string
}

// Message は知らせの画面の中身。
type Message struct {
	Status  int
	Code    string
	Body    []string
	Address string
	// Detail は利用側の開発者向けの説明（ライブラリのエラーなど）
	Detail string
	Links  []Link
}

func (s *Server) renderMessage(w http.ResponseWriter, r *http.Request, status int, title string, m Message, viewer *store.User) {
	p := s.newPage(w, r, title, "message", viewer)
	m.Status = status
	p.Data = m
	s.render(w, r, status, "message", p)
}

// renderError は状態コードに合わせたエラーの画面を出す。
func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int) {
	title, body := "エラーが発生しました", "問題が発生しました。しばらくしてから、もう一度お試しください。"
	switch status {
	case http.StatusNotFound:
		title, body = "ページが見つかりません", "URL が正しいか確かめてください。"
	case http.StatusForbidden:
		title, body = "操作を受け付けられませんでした", "画面を開き直してから、もう一度お試しください。長いあいだ開いたままだった画面では、この表示になることがあります。"
	case http.StatusBadRequest:
		title, body = "リクエストを処理できませんでした", "画面を開き直してから、もう一度お試しください。"
	case http.StatusMethodNotAllowed:
		title, body = "この操作はできません", "画面のボタンから操作してください。"
	case http.StatusServiceUnavailable:
		title, body = "一時的に利用できません", "しばらくしてから、もう一度お試しください。"
	case http.StatusTooManyRequests:
		title, body = "しばらく時間をおいてください", "短い時間に同じ操作が続いたため、受け付けを一時的に止めています。しばらく待ってから、もう一度お試しください。"
	}
	s.renderMessage(w, r, status, title, Message{Body: []string{body}, Links: []Link{{Href: "/", Label: "最初の画面へ戻る"}}}, nil)
}

func (s *Server) internalError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.ErrorContext(r.Context(), "内部エラー", "method", r.Method, "pattern", r.Pattern, "err", err)
	s.renderError(w, r, http.StatusInternalServerError)
}

// safeNext は戻り先として使ってよい自サイト内のパスかを確かめ、だめなら fallback を返す。
func safeNext(next, fallback string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.Contains(next, `\`) {
		return fallback
	}
	for _, r := range next {
		if r < 0x20 || r == 0x7f {
			return fallback
		}
	}
	return next
}

func redirect(w http.ResponseWriter, r *http.Request, to string) {
	http.Redirect(w, r, to, http.StatusSeeOther)
}
