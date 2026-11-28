package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/notify"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/validate"
)

const (
	maxPasskeyNameLen = 64
	accountPasskeys   = "/account#passkeys"
	// 最近使ったとみなす期間（一覧の LED を点ける）
	recentUse = 90 * 24 * time.Hour
)

// requireSession はログインしていなければログイン画面へ送る。
func (s *Server) requireSession(w http.ResponseWriter, r *http.Request) (store.Session, store.User, bool) {
	se, u, ok, err := s.currentSession(r)
	if err != nil {
		s.internalError(w, r, err)
		return se, u, false
	}
	if !ok {
		redirect(w, r, "/login")
		return se, u, false
	}
	return se, u, true
}

func reauthURL(next string) string { return "/reauth?next=" + url.QueryEscape(next) }

// PasskeyView は一覧の 1 行。
type PasskeyView struct {
	ID         string
	Name       string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	Synced     bool
	Recent     bool
}

type accountData struct {
	Passkeys []PasskeyView
	Limit    int
	Full     bool
	Recent   bool // 直近の本人確認が済んでいる
	Rename   string
}

func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, status int, se store.Session, u store.User, f *Form, section string) {
	pks, err := s.st.ListPasskeys(r.Context(), u.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	now := s.now()
	d := accountData{Limit: s.opts.PasskeyLimit, Full: len(pks) >= s.opts.PasskeyLimit, Recent: s.recentlyVerified(se)}
	for _, p := range pks {
		d.Passkeys = append(d.Passkeys, PasskeyView{
			ID: p.ID, Name: p.Name, CreatedAt: p.CreatedAt, LastUsedAt: p.LastUsedAt, Synced: p.BackupState,
			Recent: p.LastUsedAt != nil && now.Sub(*p.LastUsedAt) <= recentUse,
		})
	}
	p := s.newPage(w, r, "アカウント", "account", &u)
	if f != nil {
		p.Form = f
		p.Form.Values["section"] = section
	}
	if p.Form.Get("display_name") == "" && section != "profile" {
		p.Form.Values["display_name"] = u.DisplayName
	}
	p.Data = d
	s.render(w, r, status, "account", p)
}

func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	se, u, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	s.renderAccount(w, r, http.StatusOK, se, u, nil, "")
}

func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request) {
	se, u, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	name := validate.NormalizeDisplayName(r.PostFormValue("display_name"))
	if m := validate.DisplayName(name); m != "" {
		f := NewForm()
		f.Values["display_name"] = name
		f.Errors["display_name"] = m
		s.renderAccount(w, r, http.StatusUnprocessableEntity, se, u, f, "profile")
		return
	}
	if err := s.st.UpdateDisplayName(r.Context(), u.ID, name, s.now()); err != nil {
		s.internalError(w, r, err)
		return
	}
	s.setFlash(w, "profile_saved")
	redirect(w, r, "/account")
}

// handlePassword はパスワードを変える。現在のパスワードの入力を本人確認として扱う。
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	se, u, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	cur := r.PostFormValue("current_password")
	next := r.PostFormValue("new_password")
	confirm := r.PostFormValue("new_password_confirm")
	f := NewForm()
	if cur == "" {
		f.Errors["current_password"] = "現在のパスワードを入力してください"
	}
	if m := validate.Password(next); m != "" {
		f.Errors["new_password"] = m
	} else if next != confirm {
		f.Errors["new_password_confirm"] = "確認のため、同じパスワードを入力してください"
	}
	if len(f.Errors) > 0 {
		s.renderAccount(w, r, http.StatusUnprocessableEntity, se, u, f, "password")
		return
	}
	_, err := s.checkPassword(r.Context(), u.Email, cur, s.clientIP(r))
	var locked *lockedError
	switch {
	case err == nil:
	case errors.As(err, &locked):
		f.Code, f.Message = codeTooManyAttempts,
			fmt.Sprintf("パスワードの誤りが続いたため、しばらく変更できません。%d 分ほど待ってから、もう一度お試しください。", retryAfter(w, locked.retryAfter))
		s.renderAccount(w, r, http.StatusTooManyRequests, se, u, f, "password")
		return
	case errors.Is(err, errInvalidCredentials), errors.Is(err, errEmailUnverified), errors.Is(err, errAccountDisabled):
		f.Code = "invalid_credentials"
		f.Errors["current_password"] = "現在のパスワードが正しくありません"
		s.renderAccount(w, r, http.StatusUnauthorized, se, u, f, "password")
		return
	default:
		s.internalError(w, r, err)
		return
	}
	hash, err := s.opts.Hasher.Hash(r.Context(), next)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if err := s.st.ChangePassword(r.Context(), u.ID, hash, se.ID, s.now()); err != nil {
		s.internalError(w, r, err)
		return
	}
	if err := s.st.MarkVerified(r.Context(), se.ID, s.now()); err != nil {
		s.log.Warn("本人確認の時刻を更新できませんでした", "err", err)
	}
	s.log.Info("パスワードを変更しました", "user_id", u.ID)
	s.setFlash(w, "password_changed")
	redirect(w, r, "/account")
}

// normalizePasskeyName はパスキーの名前を整えて検査する。
func normalizePasskeyName(s string) (string, string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return s, "名前を入力してください"
	}
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxPasskeyNameLen {
		return s, "名前は 64 文字以下にしてください"
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return s, "名前に制御文字は使えません"
		}
	}
	return s, ""
}

func (s *Server) handlePasskeyRename(w http.ResponseWriter, r *http.Request) {
	se, u, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	name, msg := normalizePasskeyName(r.PostFormValue("name"))
	if msg != "" {
		f := NewForm()
		f.Values["rename_id"], f.Values["name"] = id, name
		f.Errors["name"] = msg
		s.renderAccount(w, r, http.StatusUnprocessableEntity, se, u, f, "passkeys")
		return
	}
	err := s.st.RenamePasskey(r.Context(), u.ID, id, name)
	if errors.Is(err, store.ErrNotFound) {
		s.setFlash(w, "passkey_missing")
		redirect(w, r, accountPasskeys)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	s.setFlash(w, "passkey_renamed")
	redirect(w, r, accountPasskeys)
}

func (s *Server) handlePasskeyDelete(w http.ResponseWriter, r *http.Request) {
	se, u, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.recentlyVerified(se) {
		redirect(w, r, reauthURL(accountPasskeys))
		return
	}
	p, err := s.st.DeletePasskey(r.Context(), u.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.setFlash(w, "passkey_missing")
		redirect(w, r, accountPasskeys)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	s.log.Info("パスキーを削除しました", "user_id", u.ID, "passkey_id", p.ID)
	s.notifyPasskeyChanged(u, "removed", p.Name)
	s.setFlash(w, "passkey_removed")
	redirect(w, r, accountPasskeys)
}

func (s *Server) notifyPasskeyChanged(u store.User, action, name string) {
	s.notify("passkey_changed", notify.Message{
		Template: "passkey_changed", To: u.Email,
		Data: map[string]string{
			"name": u.DisplayName, "action": action, "passkey_name": name,
			"account_url": s.opts.Issuer + "/account",
		},
	})
}

// ---- 本人確認 ----

func (s *Server) renderReauth(w http.ResponseWriter, r *http.Request, status int, u store.User, next string, f *Form) {
	n, err := s.st.CountPasskeys(r.Context(), u.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	p := s.newPage(w, r, "本人確認", "auth", &u)
	if f != nil {
		p.Form = f
	}
	p.Data = map[string]any{"Next": next, "HasPasskeys": n > 0}
	s.render(w, r, status, "reauth", p)
}

func (s *Server) handleReauthPage(w http.ResponseWriter, r *http.Request) {
	_, u, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	s.renderReauth(w, r, http.StatusOK, u, safeNext(r.URL.Query().Get("next"), "/account"), nil)
}

func (s *Server) handleReauth(w http.ResponseWriter, r *http.Request) {
	se, u, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	next := safeNext(r.PostFormValue("next"), "/account")
	pass := r.PostFormValue("password")
	f := NewForm()
	if pass == "" {
		f.Errors["password"] = "パスワードを入力してください"
		s.renderReauth(w, r, http.StatusUnprocessableEntity, u, next, f)
		return
	}
	_, err := s.checkPassword(r.Context(), u.Email, pass, s.clientIP(r))
	var locked *lockedError
	switch {
	case err == nil:
	case errors.As(err, &locked):
		f.Code, f.Message = codeTooManyAttempts,
			fmt.Sprintf("パスワードの誤りが続いたため、しばらく確認できません。%d 分ほど待ってから、もう一度お試しください。", retryAfter(w, locked.retryAfter))
		s.renderReauth(w, r, http.StatusTooManyRequests, u, next, f)
		return
	case errors.Is(err, errInvalidCredentials), errors.Is(err, errEmailUnverified), errors.Is(err, errAccountDisabled):
		f.Code = "invalid_credentials"
		f.Errors["password"] = "パスワードが正しくありません"
		s.renderReauth(w, r, http.StatusUnauthorized, u, next, f)
		return
	default:
		s.internalError(w, r, err)
		return
	}
	if err := s.st.MarkVerified(r.Context(), se.ID, s.now()); err != nil {
		s.internalError(w, r, err)
		return
	}
	redirect(w, r, next)
}
