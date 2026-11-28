package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/notify"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/token"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/validate"
)

// genericSalutation は、メールアドレスの確認が済んでいない人へのメールの宛名。
// 登録した表示名は他人が自由に書けるので、確認前の宛先へのメールには入れない。
const genericSalutation = "ご利用者"

// salutation はメールの宛名を返す。確認済みの人だけ表示名を使う。
func salutation(u store.User) string {
	if u.EmailVerifiedAt == nil {
		return genericSalutation
	}
	return u.DisplayName
}

// ---- アカウント登録 ----

func (s *Server) handleSignupPage(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(w, r, "アカウントを作る", "signup", nil)
	s.render(w, r, http.StatusOK, "signup", p)
}

// handleSignup はアカウントを作る。登録済みのアドレスでも、応答（画面・状態コード）は未登録のときと同じにし、
// 登録済みの宛先には「すでに登録されています」のメール（account_exists）を送る。
func (s *Server) handleSignup(w http.ResponseWriter, r *http.Request) {
	email := validate.NormalizeEmail(r.PostFormValue("email"))
	name := validate.NormalizeDisplayName(r.PostFormValue("display_name"))
	pass := r.PostFormValue("password")
	f := NewForm()
	f.Values["email"], f.Values["display_name"] = email, name
	if m := validate.DisplayName(name); m != "" {
		f.Errors["display_name"] = m
	}
	if m := validate.Email(email); m != "" {
		f.Errors["email"] = m
	}
	if m := validate.Password(pass); m != "" {
		f.Errors["password"] = m
	}
	if len(f.Errors) > 0 {
		p := s.newPage(w, r, "アカウントを作る", "signup", nil)
		p.Form = f
		s.render(w, r, http.StatusUnprocessableEntity, "signup", p)
		return
	}
	if !s.limitEmail(w, r, scopeMailEmail, email, s.opts.RateLimits.MailPerEmail) {
		return
	}
	// メールアドレスの重複を確かめる前にハッシュを計算し、登録済みかどうかで応答時間が変わらないようにする
	hash, err := s.opts.Hasher.Hash(r.Context(), pass)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	tok, tokHash, err := token.New()
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	now := s.now()
	u := store.User{ID: s.opts.NewID(), Email: email, DisplayName: name, PasswordHash: hash, CreatedAt: now, UpdatedAt: now}
	et := store.EmailToken{TokenHash: tokHash, UserID: u.ID, Purpose: store.PurposeVerify, ExpiresAt: now.Add(s.opts.VerifyTokenTTL)}
	switch err := s.st.CreateUser(r.Context(), u, &et); {
	case errors.Is(err, store.ErrEmailTaken):
		s.sendAccountExists(email)
		s.log.Info("登録済みのアドレスへの登録を受け付けました（案内のメールを送ります）")
	case err != nil:
		s.internalError(w, r, err)
		return
	default:
		// notifier が落ちていても登録は成功させる。失敗はログに残り、再送の画面で回復できる
		s.sendVerifyEmail(u, tok)
		s.log.Info("ユーザーを登録しました", "user_id", u.ID)
	}
	s.renderMessage(w, r, http.StatusOK, "確認メールを送りました", Message{
		Code: "signup_done",
		Body: []string{
			"次のアドレスにメールを送りました。メールのリンクを開くと登録が終わり、ログインできるようになります。リンクの有効期限は 24 時間です。",
			"このアドレスがすでに登録されている場合は、ログインの方法を案内するメールが届きます。",
		},
		Address: email,
		Links:   []Link{{Href: "/login", Label: "ログイン画面へ"}, {Href: "/verify/resend", Label: "メールが届かない場合"}},
	}, nil)
}

func (s *Server) link(path, tok string) string {
	return s.opts.Issuer + path + "?token=" + url.QueryEscape(tok)
}

func (s *Server) notify(name string, m notify.Message) {
	m.Data["brand_name"] = s.opts.BrandName
	m.IdempotencyKey = "auth:" + m.Template + ":" + s.opts.NewID()
	s.background(name, func(ctx context.Context) error {
		if err := s.opts.Notifier.Send(ctx, m); err != nil {
			return fmt.Errorf("メール（%s）の依頼に失敗しました: %w", m.Template, err)
		}
		return nil
	})
}

func (s *Server) sendVerifyEmail(u store.User, tok string) {
	s.notify("verify_email", notify.Message{
		Template: "verify_email", To: u.Email,
		Data: map[string]string{"name": salutation(u), "verify_url": s.link("/verify", tok)},
	})
}

// sendAccountExists は、登録済みのアドレスで登録しようとした人に、ログインか再設定を案内する。
// 無効化されたアカウントには送らない。
func (s *Server) sendAccountExists(email string) {
	s.background("account_exists", func(ctx context.Context) error {
		u, err := s.st.GetUserByEmail(ctx, email)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if u.DisabledAt != nil {
			return nil
		}
		s.notify("account_exists", notify.Message{
			Template: "account_exists", To: u.Email,
			Data: map[string]string{"login_url": s.opts.Issuer + "/login", "reset_url": s.opts.Issuer + "/forgot"},
		})
		return nil
	})
}

// ---- メール確認 ----

const (
	sealVerify        = "verify"
	sealReset         = "reset"
	verifyCookieTTL   = 5 * 60
	resetCookieMaxAge = 30 * 60
)

// handleVerify はメール確認のリンクを受ける。トークンを使ったらすぐに、トークンを含まない /verify へ転送し、
// 結果は署名付きの短い Cookie で渡す（トークンが履歴や Referer に残らないように）。
func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	if raw, present := r.URL.Query()["token"]; present {
		noReferrer(w)
		result := "invalid"
		if h, err := token.Hash(raw[0]); err == nil {
			u, err := s.st.ConsumeVerifyToken(r.Context(), h, s.now())
			switch {
			case err == nil:
				s.log.Info("メールアドレスを確認しました", "user_id", u.ID)
				result = "ok:" + u.ID
			case !errors.Is(err, store.ErrTokenInvalid):
				s.internalError(w, r, err)
				return
			}
		}
		http.SetCookie(w, s.cookie(s.verifyCookie, s.seal(sealVerify, result), verifyCookieTTL))
		redirect(w, r, "/verify")
		return
	}
	result, _ := s.readSealed(r, s.verifyCookie, sealVerify)
	s.clearCookie(w, s.verifyCookie)
	if uid, ok := strings.CutPrefix(result, "ok:"); ok {
		u, err := s.st.GetUserByID(r.Context(), uid)
		if err == nil {
			s.renderMessage(w, r, http.StatusOK, "メールアドレスを確認しました", Message{
				Code:    "verified",
				Body:    []string{"登録が終わりました。このアカウントでログインできます。"},
				Address: u.Email,
				Links:   []Link{{Href: "/login", Label: "ログイン"}},
			}, nil)
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			s.internalError(w, r, err)
			return
		}
	}
	s.renderMessage(w, r, http.StatusBadRequest, "リンクが無効か、期限が切れています", Message{
		Code:  "token_invalid",
		Body:  []string{"確認のリンクは一度しか使えません。期限が切れた場合は、確認メールを送り直してください。すでに確認が済んでいる場合は、そのままログインできます。"},
		Links: []Link{{Href: "/verify/resend", Label: "確認メールを送り直す"}, {Href: "/login", Label: "ログイン"}},
	}, nil)
}

// issueEmailToken はメールトークンを発行する。直前（MailThrottle 以内）に発行済みなら ok=false を返す。
func (s *Server) issueEmailToken(ctx context.Context, u store.User, purpose store.Purpose, d time.Duration) (string, bool, error) {
	now := s.now()
	recent, err := s.st.HasUnusedTokenExpiringAfter(ctx, u.ID, purpose, now.Add(d-s.opts.MailThrottle))
	if err != nil {
		return "", false, err
	}
	if recent {
		s.log.Info("直前に送ったばかりなので、メールの再送を見送りました", "user_id", u.ID, "purpose", string(purpose))
		return "", false, nil
	}
	tok, h, err := token.New()
	if err != nil {
		return "", false, err
	}
	if err := s.st.InsertEmailToken(ctx, store.EmailToken{TokenHash: h, UserID: u.ID, Purpose: purpose, ExpiresAt: now.Add(d)}); err != nil {
		return "", false, err
	}
	return tok, true, nil
}

// emailOnlyForm は email だけのフォームを読む。形式が不正なら画面を出し直して false を返す
// （形式の検査だけなので、登録の有無は漏れない）。形式が正しければ、宛先ごとの回数の上限も確かめる。
func (s *Server) emailOnlyForm(w http.ResponseWriter, r *http.Request, page, title string) (string, bool) {
	email := validate.NormalizeEmail(r.PostFormValue("email"))
	if m := validate.Email(email); m != "" {
		p := s.newPage(w, r, title, "auth", nil)
		p.Form.Values["email"] = email
		p.Form.Errors["email"] = m
		s.render(w, r, http.StatusUnprocessableEntity, page, p)
		return "", false
	}
	if !s.limitEmail(w, r, scopeMailEmail, email, s.opts.RateLimits.MailPerEmail) {
		return "", false
	}
	return email, true
}

func (s *Server) handleResendPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "resend", s.newPage(w, r, "確認メールの再送", "auth", nil))
}

// handleResend は確認メールを送り直す。登録の有無が応答や応答時間から分からないよう、
// 検索から送信までをバックグラウンドで行い、常に同じ画面を返す。
func (s *Server) handleResend(w http.ResponseWriter, r *http.Request) {
	email, ok := s.emailOnlyForm(w, r, "resend", "確認メールの再送")
	if !ok {
		return
	}
	s.background("resend_verification", func(ctx context.Context) error {
		u, err := s.st.GetUserByEmail(ctx, email)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if u.EmailVerifiedAt != nil || u.DisabledAt != nil {
			return nil
		}
		tok, ok, err := s.issueEmailToken(ctx, u, store.PurposeVerify, s.opts.VerifyTokenTTL)
		if err != nil || !ok {
			return err
		}
		s.sendVerifyEmail(u, tok)
		return nil
	})
	s.renderMessage(w, r, http.StatusAccepted, "確認メールを送りました", Message{
		Code: "resend_done",
		Body: []string{
			"確認が済んでいないアカウントがあれば、次のアドレスに確認のメールが届きます。",
			"数分たっても届かない場合は、迷惑メールのフォルダーも確認してください。",
		},
		Address: email,
		Links:   []Link{{Href: "/login", Label: "ログイン画面へ"}},
	}, nil)
}
