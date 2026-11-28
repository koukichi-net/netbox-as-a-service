package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/oauth2"
)

// loginState はログイン前の状態。暗号化して Cookie に入れ、callback で照合して消す。
type loginState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Next     string `json:"next"`
	Expires  int64  `json:"exp"`
}

const loginStateTTL = 10 * time.Minute

// maxCookieValue はセッションの Cookie の値の上限。ブラウザーは名前と属性を含めて約 4KB を超える Cookie を捨てる。
const maxCookieValue = 3800

// revokeTimeout はログアウトのときにアクセストークンを失効させる要求の時間の上限。
const revokeTimeout = 3 * time.Second

func randomString() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Link は案内の画面に出すボタン。
type Link struct{ Href, Label string }

// Notice は案内の画面（shared/message.html）に渡す値。
type Notice struct {
	Code    string
	Body    []string
	Address string
	Links   []Link
}

// RenderMessage は案内の画面を出す。
func (s *Server) RenderMessage(w http.ResponseWriter, r *http.Request, status int, title string, m Notice) {
	p := s.NewPage(w, r, title, "auth")
	p.Data = m
	s.Render(w, r, status, "message", p)
}

// home はログイン後の既定の行き先。
func (s *Server) home() string {
	if s.Portal == PortalAdmin {
		return "/"
	}
	return "/instances"
}

// Login は auth の authorize へ送る（PKCE S256、state、nonce）。ログイン済みなら行き先へ送る。
func (s *Server) Login(w http.ResponseWriter, r *http.Request) {
	next := SafeNext(r.URL.Query().Get("next"))
	if ViewerFrom(r.Context()) != nil {
		if next == "" {
			next = s.home()
		}
		Redirect(w, r, next)
		return
	}
	if err, ok := r.Context().Value(sessionErrKey).(error); ok && err != nil {
		s.RenderError(w, r, http.StatusServiceUnavailable)
		return
	}
	ls := loginState{State: randomString(), Nonce: randomString(), Verifier: oauth2.GenerateVerifier(),
		Next: next, Expires: s.now().Add(loginStateTTL).Unix()}
	to, err := s.OIDC.AuthCodeURL(r.Context(), ls.State, ls.Nonce, ls.Verifier)
	if err != nil {
		s.Logger.Error("oidc setup", "err", err)
		s.RenderError(w, r, http.StatusServiceUnavailable)
		return
	}
	val, err := s.loginSealer.seal(s.loginCookie, ls)
	if err != nil {
		s.Logger.Error("seal", "err", err)
		s.RenderError(w, r, http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, s.cookie(s.loginCookie, val, int(loginStateTTL/time.Second), time.Time{}))
	Redirect(w, r, to)
}

func (s *Server) readLoginState(r *http.Request) *loginState {
	c, err := r.Cookie(s.loginCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	var ls loginState
	if err := s.loginSealer.open(s.loginCookie, c.Value, &ls); err != nil {
		return nil
	}
	if ls.State == "" || ls.Nonce == "" || ls.Verifier == "" || s.now().Unix() >= ls.Expires {
		return nil
	}
	return &ls
}

func (s *Server) loginRetry(w http.ResponseWriter, r *http.Request, status int, title string, body ...string) {
	s.RenderMessage(w, r, status, title, Notice{Code: "login_failed", Body: body, Links: []Link{{"/login", "もう一度ログインする"}}})
}

// Callback は auth から戻ってきたところ。state を照合し、コードを交換して ID トークンを検証し、セッションを作る。
func (s *Server) Callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ls := s.readLoginState(r)
	s.clearCookie(w, s.loginCookie)
	if ls == nil || q.Get("state") == "" || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(ls.State)) != 1 {
		// 別のタブで先にログインを終えていれば、そのまま使ってもらう。
		if ViewerFrom(r.Context()) != nil {
			Redirect(w, r, s.home())
			return
		}
		s.Logger.Info("login callback: state が一致しません", "has_state_cookie", ls != nil)
		s.loginRetry(w, r, http.StatusBadRequest, "ログインをやり直してください",
			"ログインの途中で時間がたったか、別の画面でログインを始めたため、続けられませんでした。")
		return
	}
	if e := q.Get("error"); e != "" {
		s.Logger.Info("login callback: auth がエラーを返しました", "error", truncate(e, 64))
		switch e {
		case "access_denied":
			s.loginRetry(w, r, http.StatusForbidden, "ログインできませんでした", "このアカウントでは、このサービスを使えません。")
		default:
			s.loginRetry(w, r, http.StatusBadRequest, "ログインできませんでした", "ログインを完了できませんでした。もう一度お試しください。")
		}
		return
	}
	code := q.Get("code")
	if code == "" {
		s.loginRetry(w, r, http.StatusBadRequest, "ログインをやり直してください", "ログインの結果を受け取れませんでした。")
		return
	}
	tok, err := s.OIDC.Exchange(r.Context(), code, ls.Verifier, ls.Nonce)
	if err != nil {
		s.Logger.Warn("login callback: コードを交換できません", "err", err)
		s.loginRetry(w, r, http.StatusBadGateway, "ログインを完了できませんでした",
			"ログインの確認に失敗しました。しばらくしてから、もう一度お試しください。")
		return
	}
	info, err := s.OIDC.UserInfo(r.Context(), tok.AccessToken)
	if err != nil || info.Subject != tok.Subject {
		s.Logger.Warn("login callback: userinfo を確かめられません", "err", err)
		s.loginRetry(w, r, http.StatusBadGateway, "ログインを完了できませんでした",
			"ログインの確認に失敗しました。しばらくしてから、もう一度お試しください。")
		return
	}
	if s.RequiredGroup != "" && !(&Viewer{Groups: info.Groups}).InGroup(s.RequiredGroup) {
		s.Logger.Info("login callback: 必要なグループがありません", "sub", info.Subject)
		s.renderNoGroup(w, r)
		return
	}
	now := s.now()
	exp := tok.Expiry
	if exp.IsZero() || exp.After(now.Add(maxSessionTTL)) {
		exp = now.Add(maxSessionTTL)
	}
	val, err := s.sessionSealer.seal(s.sessionCookie, session{
		AccessToken: tok.AccessToken, Subject: tok.Subject, Expires: exp.Unix(),
	})
	if err != nil {
		s.Logger.Error("seal", "err", err)
		s.RenderError(w, r, http.StatusInternalServerError)
		return
	}
	if len(val) > maxCookieValue {
		// ブラウザーの上限（約 4KB）を超えると Cookie が捨てられ、ログインの画面に戻り続ける。理由を画面で知らせる。
		s.Logger.Error("セッションの Cookie が大きすぎます", "bytes", len(val), "sub", info.Subject)
		s.RenderMessage(w, r, http.StatusInternalServerError, "ログインを完了できませんでした", Notice{
			Code: "session_too_large",
			Body: []string{
				"ログインの情報が大きすぎて、ブラウザーに保存できませんでした。",
				"時間をおいても続く場合は、運営にお問い合わせください。",
			},
			Address: s.SupportEmail,
		})
		return
	}
	s.cache.put(tok.AccessToken, info, now)
	http.SetCookie(w, s.cookie(s.sessionCookie, val, 0, exp))
	s.Logger.Info("ログインしました", "sub", info.Subject)
	next := ls.Next
	if next == "" {
		next = s.home()
	}
	Redirect(w, r, next)
}

// afterLogout は auth から戻る先（auth の clients.yaml の post_logout_redirect_uris と同じ値）。
func (s *Server) afterLogout() string {
	if s.Portal == PortalAdmin {
		return "/login"
	}
	return "/"
}

// PostLogoutRedirectURL は auth に登録する post_logout_redirect_uri。
func (s *Server) PostLogoutRedirectURL() string { return s.PublicURL + s.afterLogout() }

// Logout は POST /logout。portal のセッションを消し、アクセストークンを失効させてから auth の end_session へ送る。
// 失効に失敗してもログアウトは続ける。ログインしていなければ（期限切れなど）消すものはないので、CSRF を見ずに戻すだけにする。
func (s *Server) Logout() http.HandlerFunc {
	post := s.POST(func(w http.ResponseWriter, r *http.Request) {
		v := ViewerFrom(r.Context())
		s.clearCookie(w, s.sessionCookie)
		s.cache.drop(v.accessToken)
		ctx, cancel := context.WithTimeout(r.Context(), revokeTimeout)
		if err := s.OIDC.Revoke(ctx, v.accessToken); err != nil {
			s.Logger.Warn("ログアウト: アクセストークンを失効させられませんでした", "sub", v.ID, "err", err)
		}
		cancel()
		if s.Portal == PortalUser {
			s.SetFlash(w, "signed_out", "")
		}
		s.Logger.Info("ログアウトしました", "sub", v.ID)
		Redirect(w, r, s.OIDC.EndSessionURL(r.Context(), s.PostLogoutRedirectURL()))
	})
	return func(w http.ResponseWriter, r *http.Request) {
		if ViewerFrom(r.Context()) == nil {
			s.clearCookie(w, s.sessionCookie)
			Redirect(w, r, s.afterLogout())
			return
		}
		post(w, r)
	}
}

// renderNoGroup は管理者ポータルに必要なグループが無い人への案内。
func (s *Server) renderNoGroup(w http.ResponseWriter, r *http.Request) {
	rp := url.QueryEscape(s.PostLogoutRedirectURL())
	s.RenderMessage(w, r, http.StatusForbidden, "管理者の権限がありません", Notice{
		Code: "no_group",
		Body: []string{
			"ログインしたアカウントは、NaaS の管理者に登録されていません。",
			"管理者のアカウントで入り直すか、ほかの管理者に権限の付与を依頼してください。",
		},
		Links: []Link{{s.OIDC.Issuer() + "/logout?rp=" + rp, "別のアカウントでログインする"}},
	})
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
