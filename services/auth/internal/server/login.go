package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/oidcop"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/validate"
)

// afterLogin は利用側を経由せずにログインしたときの戻り先。
func (s *Server) afterLogin() string {
	if s.opts.DefaultReturnURL != "" {
		return s.opts.DefaultReturnURL
	}
	return "/account"
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	_, _, ok, err := s.currentSession(r)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if ok {
		redirect(w, r, "/account")
		return
	}
	redirect(w, r, "/login")
}

// loadAuthRequest はクエリかフォームの ar から認可リクエストを読む。ar がなければ nil。
// 期限切れなどで読めなければ、その旨の画面を出して ok=false を返す。
func (s *Server) loadAuthRequest(w http.ResponseWriter, r *http.Request, id string) (*store.AuthRequest, bool) {
	if id == "" {
		return nil, true
	}
	a, err := s.st.GetAuthRequest(r.Context(), id, s.now())
	if errors.Is(err, store.ErrNotFound) {
		s.renderAuthRequestExpired(w, r)
		return nil, false
	}
	if err != nil {
		s.internalError(w, r, err)
		return nil, false
	}
	return &a, true
}

func (s *Server) renderAuthRequestExpired(w http.ResponseWriter, r *http.Request) {
	m := Message{
		Code: "auth_request_expired",
		Body: []string{"ログインの手続きの期限が切れたか、すでに完了しています。利用していたサービスの画面から、もう一度ログインしてください。"},
	}
	if s.opts.DefaultReturnURL != "" {
		m.Links = []Link{{Href: s.opts.DefaultReturnURL, Label: "サービスに戻る"}}
	} else {
		m.Links = []Link{{Href: "/login", Label: "ログイン画面へ"}}
	}
	s.renderMessage(w, r, http.StatusBadRequest, "ログインの手続きを続けられません", m, nil)
}

func (s *Server) clientView(clientID string) *Client {
	c, ok := s.opts.Clients.Get(clientID)
	if !ok {
		return nil
	}
	return &Client{Name: c.Name, Host: c.RedirectHost()}
}

// sessionSatisfies はいまのセッションで、認可リクエストの prompt と max_age を満たすかを返す。
func (s *Server) sessionSatisfies(se store.Session, a *store.AuthRequest) bool {
	if a.HasPrompt(oidc.PromptSelectAccount) {
		return false
	}
	if a.MaxAge != nil {
		if *a.MaxAge == 0 {
			// prompt=login か max_age=0。リクエストのあとにログインしていること
			return !se.AuthTime.Before(a.CreatedAt)
		}
		return s.now().Sub(se.AuthTime) <= time.Duration(*a.MaxAge)*time.Second
	}
	return true
}

// finishAuthRequest はログイン済みの利用者で認可リクエストを完了し、ライブラリのコールバックへ送る。
// 利用側が必要とするグループに入っていなければ、利用側には戻さずにこの画面で知らせる。
// ただし prompt=none（画面を出さない約束）のときは、利用側に access_denied を返す。
func (s *Server) finishAuthRequest(w http.ResponseWriter, r *http.Request, se store.Session, u store.User, a *store.AuthRequest) {
	c, ok := s.opts.Clients.Get(a.ClientID)
	if !ok {
		s.renderAuthRequestExpired(w, r)
		return
	}
	if c.RequiredGroup != "" {
		groups, err := s.st.UserGroups(r.Context(), u.ID)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		u.Groups = groups
		if !u.InGroup(c.RequiredGroup) {
			s.log.Info("必要なグループに入っていないため、ログインを止めました", "user_id", u.ID, "client_id", c.ID)
			if a.HasPrompt(oidc.PromptNone) {
				op.AuthRequestError(w, r, &oidcop.AuthRequest{AuthRequest: *a},
					oidc.ErrAccessDenied().WithDescription("the user is not a member of the required group"), s.provider)
				return
			}
			p := s.newPage(w, r, "このサービスを使う権限がありません", "message", &u)
			p.Client = s.clientView(c.ID)
			p.Data = map[string]string{"Next": oidcop.LoginURL(a.ID)}
			s.render(w, r, http.StatusForbidden, "forbidden", p)
			return
		}
	}
	err := s.st.CompleteAuthRequest(r.Context(), a.ID, u.ID, se.ID, se.AMR, se.AuthTime, s.now())
	if errors.Is(err, store.ErrNotFound) {
		s.renderAuthRequestExpired(w, r)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	redirect(w, r, "/authorize/callback?id="+url.QueryEscape(a.ID))
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, status int, a *store.AuthRequest, f *Form) {
	p := s.newPage(w, r, "ログイン", "login", nil)
	if f != nil {
		p.Form = f
	}
	data := map[string]string{}
	if a != nil {
		p.Client = s.clientView(a.ClientID)
		// ログインのあと、この認可要求の redirect_uri（登録済みと照合済み）へ転送される
		p.formAction = []string{clients.Origin(a.RedirectURI)}
		data["AR"] = a.ID
		if p.Form.Get("email") == "" && a.LoginHint != "" {
			p.Form.Values["email"] = validate.NormalizeEmail(a.LoginHint)
		}
	} else {
		// 利用側を経由しないログインは、ログインのあと既定の戻り先（利用者ポータル）へ転送される
		p.formAction = []string{clients.Origin(s.afterLogin())}
	}
	p.Data = data
	s.render(w, r, status, "login", p)
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	a, ok := s.loadAuthRequest(w, r, r.URL.Query().Get("ar"))
	if !ok {
		return
	}
	se, u, loggedIn, err := s.currentSession(r)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if a != nil {
		if loggedIn && s.sessionSatisfies(se, a) {
			s.finishAuthRequest(w, r, se, u, a)
			return
		}
		if a.HasPrompt(oidc.PromptNone) {
			op.AuthRequestError(w, r, &oidcop.AuthRequest{AuthRequest: *a}, oidc.ErrLoginRequired(), s.provider)
			return
		}
	} else if loggedIn {
		redirect(w, r, s.afterLogin())
		return
	}
	s.renderLogin(w, r, http.StatusOK, a, nil)
}

// continueAfterLogin はログインのあとの行き先。認可リクエストがあれば /login?ar= に戻して続きを処理する。
func (s *Server) continueAfterLogin(arID string) string {
	if arID != "" {
		return oidcop.LoginURL(arID)
	}
	return s.afterLogin()
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	arID := r.PostFormValue("ar")
	a, ok := s.loadAuthRequest(w, r, arID)
	if !ok {
		return
	}
	email := validate.NormalizeEmail(r.PostFormValue("email"))
	pass := r.PostFormValue("password")
	f := NewForm()
	f.Values["email"] = email
	if email == "" {
		f.Errors["email"] = "メールアドレスを入力してください"
	} else if len(email) > validate.MaxEmailLen {
		f.Errors["email"] = "メールアドレスが長すぎます"
	}
	if pass == "" {
		f.Errors["password"] = "パスワードを入力してください"
	} else if len(pass) > validate.MaxPasswordLen*4 {
		f.Errors["password"] = "パスワードが長すぎます"
	}
	if len(f.Errors) > 0 {
		s.renderLogin(w, r, http.StatusUnprocessableEntity, a, f)
		return
	}
	if !s.limitEmail(w, r, scopeLoginEmail, email, s.opts.RateLimits.LoginPerEmail) {
		return
	}
	u, err := s.checkPassword(r.Context(), email, pass, s.clientIP(r))
	var locked *lockedError
	switch {
	case err == nil:
	case errors.As(err, &locked):
		countLogin(r.Context(), "password", "locked")
		f.Code, f.Message = codeTooManyAttempts,
			fmt.Sprintf("ログインの失敗が続いたため、しばらくログインできません。%d 分ほど待ってから、もう一度お試しください。", retryAfter(w, locked.retryAfter))
		s.renderLogin(w, r, http.StatusTooManyRequests, a, f)
		return
	case errors.Is(err, errInvalidCredentials):
		countLogin(r.Context(), "password", "failure")
		f.Code, f.Message = "invalid_credentials", "メールアドレスまたはパスワードが正しくありません。"
		s.renderLogin(w, r, http.StatusUnauthorized, a, f)
		return
	case errors.Is(err, errEmailUnverified):
		countLogin(r.Context(), "password", "email_unverified")
		f.Code, f.Message, f.Hint = "email_unverified", "メールアドレスの確認が済んでいません。届いたメールのリンクを開いてください。", "resend"
		s.renderLogin(w, r, http.StatusForbidden, a, f)
		return
	case errors.Is(err, errAccountDisabled):
		countLogin(r.Context(), "password", "disabled")
		f.Code, f.Message = "account_disabled", "このアカウントは無効にされています。管理者にお問い合わせください。"
		s.renderLogin(w, r, http.StatusForbidden, a, f)
		return
	default:
		s.internalError(w, r, err)
		return
	}
	if _, err := s.startSession(w, r, u, "pwd"); err != nil {
		s.internalError(w, r, err)
		return
	}
	countLogin(r.Context(), "password", "success")
	s.log.InfoContext(r.Context(), "ログインしました", "user_id", u.ID, "method", "password")
	redirect(w, r, s.continueAfterLogin(arID))
}

// ---- パスワードの確認 ----

const codeTooManyAttempts = "too_many_attempts"

// checkPassword が返す、確認に失敗した理由。これら以外のエラーは内部エラー。
var (
	errInvalidCredentials = errors.New("メールアドレスまたはパスワードが正しくありません")
	errEmailUnverified    = errors.New("メールアドレスの確認が済んでいません")
	errAccountDisabled    = errors.New("アカウントが無効にされています")
)

// lockedError は、失敗が続いてロック中のときに返す。
type lockedError struct {
	retryAfter time.Duration
}

func (e *lockedError) Error() string {
	return "ログインの失敗が続いたためロック中です"
}

// checkPassword はメールアドレスとパスワードを確かめる。ログイン、パスワードの変更、本人確認で共通に使う。
// 総当たりを抑えるため、同じメールアドレスで失敗が続いたらロックする。照合の前に試行の行を入れ、
// それより前の試行（失敗と、同時に照合中のもの）を数えて判定するので、同時に大量に送ってもロックをすり抜けられない。
func (s *Server) checkPassword(ctx context.Context, email, pass, ip string) (store.User, error) {
	now := s.now()
	attempt, prior, err := s.st.BeginLoginAttempt(ctx, email, truncate(ip, maxIPLen), now, now.Add(-s.opts.Lockout.Lookback()))
	if err != nil {
		if attempt != 0 {
			s.discardAttempt(ctx, attempt)
		}
		return store.User{}, err
	}
	if until, locked := s.opts.Lockout.LockedUntil(prior, now); locked {
		// ロック中はパスワードを確かめず、この試行も記録に残さない（ロックを延ばさない）
		s.discardAttempt(ctx, attempt)
		return store.User{}, &lockedError{retryAfter: until.Sub(now)}
	}
	u, err := s.st.GetUserByEmail(ctx, email)
	if errors.Is(err, store.ErrNotFound) {
		// 存在しないユーザーでも同じだけ時間をかける。試行の行は失敗の記録として残す
		s.opts.Hasher.VerifyDummy(ctx, pass)
		return store.User{}, errInvalidCredentials
	}
	if err != nil {
		s.discardAttempt(ctx, attempt)
		return store.User{}, err
	}
	ok, err := s.opts.Hasher.Verify(ctx, pass, u.PasswordHash)
	if err != nil {
		s.discardAttempt(ctx, attempt)
		return store.User{}, err
	}
	if !ok {
		return store.User{}, errInvalidCredentials
	}
	// ここからはパスワードが正しい。無効化・未確認は失敗に数えない
	if u.DisabledAt != nil {
		s.discardAttempt(ctx, attempt)
		return store.User{}, errAccountDisabled
	}
	if u.EmailVerifiedAt == nil {
		s.discardAttempt(ctx, attempt)
		return store.User{}, errEmailUnverified
	}
	if err := s.st.ClearLoginFailuresUpTo(ctx, email, attempt); err != nil {
		s.log.Error("ログイン失敗の記録を消せませんでした", "err", err)
	}
	// パラメータを変えたあとは、ログインに成功したときにハッシュを作り直す
	if s.opts.Hasher.NeedsRehash(u.PasswordHash) {
		if h, err := s.opts.Hasher.Hash(ctx, pass); err == nil {
			if err := s.st.UpdatePasswordHash(ctx, u.ID, h, now); err != nil {
				s.log.Warn("ハッシュの作り直しに失敗しました", "user_id", u.ID, "err", err)
			}
		}
	}
	return u, nil
}

func (s *Server) discardAttempt(ctx context.Context, id int64) {
	if err := s.st.DeleteLoginAttempt(context.WithoutCancel(ctx), id); err != nil {
		s.log.Error("ログインの試行の記録を消せませんでした", "err", err)
	}
}
