package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
)

// Viewer はログイン中の利用者。値は userinfo から取る。
type Viewer struct {
	ID          string // OIDC の sub
	Email       string
	DisplayName string
	Groups      []string

	accessToken string
}

// InGroup は利用者がグループに入っているかを返す。
func (v *Viewer) InGroup(g string) bool { return v != nil && slices.Contains(v.Groups, g) }

// session は暗号化して Cookie に入れるログインの状態。ID トークンは入れない（大きく、上限の 4KB を超えうるため）。
type session struct {
	AccessToken string `json:"at"`
	Subject     string `json:"sub"`
	Expires     int64  `json:"exp"`
}

type ctxKey int

const (
	viewerKey ctxKey = iota
	sessionErrKey
	forbiddenKey
)

func ViewerFrom(ctx context.Context) *Viewer {
	v, _ := ctx.Value(viewerKey).(*Viewer)
	return v
}

// userinfoTTL は userinfo の結果を覚えておく時間。
const userinfoTTL = 30 * time.Second

// maxSessionTTL はセッションの上限。アクセストークンの期限がこれより長くても、ここで切る。
const maxSessionTTL = 24 * time.Hour

type infoCache struct {
	mu sync.Mutex
	m  map[string]cachedInfo
}

type cachedInfo struct {
	info *oidcrp.UserInfo
	at   time.Time
}

func cacheKey(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func (c *infoCache) get(token string, now time.Time) *oidcrp.UserInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[cacheKey(token)]
	if !ok || now.Sub(e.at) >= userinfoTTL || now.Before(e.at) {
		return nil
	}
	return e.info
}

func (c *infoCache) put(token string, info *oidcrp.UserInfo, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]cachedInfo{}
	}
	if len(c.m) >= 10000 {
		for k, e := range c.m {
			if now.Sub(e.at) >= userinfoTTL {
				delete(c.m, k)
			}
		}
		if len(c.m) >= 10000 {
			c.m = map[string]cachedInfo{}
		}
	}
	c.m[cacheKey(token)] = cachedInfo{info: info, at: now}
}

func (c *infoCache) drop(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, cacheKey(token))
}

// userinfo は 30 秒までの結果を使い回し、それより古ければ auth に問い合わせる。
// fresh なら（状態を変える POST と、入力の前にログイン切れに気づかせたい画面）、覚えた結果を使わずに問い合わせる。
func (s *Server) userinfo(ctx context.Context, token string, fresh bool) (*oidcrp.UserInfo, error) {
	now := s.now()
	if !fresh {
		if info := s.cache.get(token, now); info != nil {
			return info, nil
		}
	}
	info, err := s.OIDC.UserInfo(ctx, token)
	if err != nil {
		s.cache.drop(token)
		return nil, err
	}
	s.cache.put(token, info, now)
	return info, nil
}

func (s *Server) readSession(r *http.Request) (*session, bool) {
	c, err := r.Cookie(s.sessionCookie)
	if err != nil || c.Value == "" {
		return nil, false
	}
	var sess session
	if err := s.sessionSealer.open(s.sessionCookie, c.Value, &sess); err != nil {
		return nil, true
	}
	if sess.AccessToken == "" || sess.Subject == "" || s.now().Unix() >= sess.Expires {
		return nil, true
	}
	return &sess, true
}

// loadSession は Cookie のセッションを userinfo で確かめ、利用者を context に入れる。
func (s *Server) loadSession(w http.ResponseWriter, r *http.Request, fresh bool) *http.Request {
	sess, present := s.readSession(r)
	if sess == nil {
		if present {
			s.clearCookie(w, s.sessionCookie)
		}
		return r
	}
	info, err := s.userinfo(r.Context(), sess.AccessToken, fresh)
	if err != nil {
		if errors.Is(err, oidcrp.ErrInvalidToken) {
			// 失効・期限切れ・無効化・auth でのログアウト。セッションを消してログインし直してもらう。
			s.clearCookie(w, s.sessionCookie)
			return r
		}
		// auth に繋がらないときはログインしていない扱いにせず、エラーを覚えておく。
		s.Logger.Error("userinfo", "err", err)
		return r.WithContext(context.WithValue(r.Context(), sessionErrKey, err))
	}
	if info.Subject != sess.Subject {
		s.Logger.Warn("userinfo の sub がセッションと一致しません")
		s.clearCookie(w, s.sessionCookie)
		return r
	}
	if s.RequiredGroup != "" && !slices.Contains(info.Groups, s.RequiredGroup) {
		s.clearCookie(w, s.sessionCookie)
		return r.WithContext(context.WithValue(r.Context(), forbiddenKey, true))
	}
	v := &Viewer{ID: info.Subject, Email: info.Email, DisplayName: info.Name, Groups: info.Groups,
		accessToken: sess.AccessToken}
	if v.DisplayName == "" {
		v.DisplayName = v.Email
	}
	return r.WithContext(context.WithValue(r.Context(), viewerKey, v))
}

// RequireLogin は未ログインならログインへ送る。元の画面は next に入れる。
// RequiredGroup があれば、そのグループの人だけを通す（グループの無い人は 403）。
func (s *Server) RequireLogin(h http.HandlerFunc) http.HandlerFunc { return s.requireLogin(h, nil, 0) }

// requireLogin は RequireLogin の本体。keep は、ログインが切れていたときに保存して戻すフォームの項目（KeepForm）、
// maxBody はその経路の本文の上限（MaxBody。0 なら DefaultMaxBody）。
func (s *Server) requireLogin(h http.HandlerFunc, keep []string, maxBody int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if v := ViewerFrom(r.Context()); v != nil {
			if s.RequiredGroup != "" && !v.InGroup(s.RequiredGroup) {
				// loadSession で止めているはずだが、ここでも確かめる。
				r = r.WithContext(context.WithValue(r.Context(), forbiddenKey, true))
			} else {
				h(w, r)
				return
			}
		}
		jsonish := strings.HasPrefix(r.URL.Path, "/api/") || wantsJSON(r)
		if err, ok := r.Context().Value(sessionErrKey).(error); ok && err != nil {
			if jsonish {
				WriteJSONError(w, http.StatusServiceUnavailable, api.CodeUnavailable, "一時的に確かめられません")
				return
			}
			s.RenderError(w, r, http.StatusServiceUnavailable)
			return
		}
		if forbidden, _ := r.Context().Value(forbiddenKey).(bool); forbidden {
			if jsonish {
				WriteJSONError(w, http.StatusForbidden, "forbidden", "権限がありません")
				return
			}
			s.renderNoGroup(w, r)
			return
		}
		if jsonish {
			WriteJSONError(w, http.StatusUnauthorized, "unauthenticated", "ログインしてください")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			s.expiredPost(w, r, keep, maxBody)
			return
		}
		next := r.URL.RequestURI()
		to := "/login"
		if next != "/" && SafeNext(next) != "" {
			to += "?next=" + url.QueryEscape(next)
		}
		Redirect(w, r, to)
	}
}

// WriteJSONError は design.md 3 章の形のエラーを JSON で返す。
func WriteJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

// SafeNext はログイン後に戻す先として安全なパスだけを返す。外部への移動にはしない。
func SafeNext(next string) string {
	if next == "" || len(next) > 2048 {
		return ""
	}
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return ""
	}
	for _, c := range next {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return ""
		}
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return ""
	}
	switch u.Path {
	case "/login", "/logout", "/auth/callback":
		return ""
	}
	return next
}

// cookie はこのポータルの Cookie を作る。COOKIE_SECURE のときは名前に __Host- が付いている。
func (s *Server) cookie(name, value string, maxAge int, expires time.Time) *http.Cookie {
	return &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: maxAge, Expires: expires,
		HttpOnly: true, Secure: s.CookieSecure, SameSite: http.SameSiteLaxMode,
	}
}

func (s *Server) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, s.cookie(name, "", -1, time.Time{}))
}

// --- CSRF ---
// ログイン中のセッション（アクセストークン）に結びつけた HMAC をトークンにする。鍵は SESSION_KEY から導く。
// ログイン前に状態を変えるフォームは無いので、ログイン前のトークンは発行しない。

func (s *Server) sign(msg string) string {
	m := hmac.New(sha256.New, s.csrfKey)
	m.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) csrfToken(r *http.Request) string {
	if v := ViewerFrom(r.Context()); v != nil {
		return s.sign("s|" + v.accessToken)
	}
	return ""
}

// CheckCSRF はフォームの csrf を確かめる。Origin が付いていれば同じホストかも確かめる。
func (s *Server) CheckCSRF(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" && o != "null" {
		u, err := url.Parse(o)
		if err != nil || u.Host != r.Host {
			return false
		}
	}
	got := r.PostFormValue("csrf")
	want := s.csrfToken(r)
	if got == "" || want == "" {
		return false
	}
	return hmac.Equal([]byte(got), []byte(want))
}

// DefaultMaxBody は POST の本文の既定の上限。
const DefaultMaxBody = 64 << 10

// POST は CSRF を確かめてからハンドラーを呼ぶ。
func (s *Server) POST(h http.HandlerFunc) http.HandlerFunc { return s.postLimit(h, 0) }

// postLimit は POST の本体。limit が 0 以下なら DefaultMaxBody。
func (s *Server) postLimit(h http.HandlerFunc, limit int64) http.HandlerFunc {
	if limit <= 0 {
		limit = DefaultMaxBody
	}
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		if err := r.ParseForm(); err != nil {
			s.RenderError(w, r, http.StatusBadRequest)
			return
		}
		if !s.CheckCSRF(r) {
			s.RenderError(w, r, http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

// prefRe は画面の好み（秘密でない短い値）に使える値。
var prefRe = regexp.MustCompile(`^[a-z0-9-]{1,16}$`)

// SetPref は画面の好み（管理者ポータルで最後に見た製品など）を Cookie に覚える。秘密の値には使わない。
func (s *Server) SetPref(w http.ResponseWriter, name, value string) {
	if !prefRe.MatchString(name) || !prefRe.MatchString(value) {
		return
	}
	http.SetCookie(w, s.cookie(s.cookieBase+"pref_"+name, value, 30*24*3600, time.Time{}))
}

// Pref は SetPref で覚えた値を返す（無いか、形が違えば空）。
func (s *Server) Pref(r *http.Request, name string) string {
	c, err := r.Cookie(s.cookieBase + "pref_" + name)
	if err != nil || !prefRe.MatchString(c.Value) {
		return ""
	}
	return c.Value
}
