package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/notify"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/token"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/validate"
)

// ---- パスワードの再設定 ----

func (s *Server) handleForgotPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "forgot", s.newPage(w, r, "パスワードの再設定", "auth", nil))
}

// handleForgot は再設定のメールを送る。確認メールの再送と同じく、登録の有無が分からないようにする。
func (s *Server) handleForgot(w http.ResponseWriter, r *http.Request) {
	email, ok := s.emailOnlyForm(w, r, "forgot", "パスワードの再設定")
	if !ok {
		return
	}
	s.background("password_reset", func(ctx context.Context) error {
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
		tok, ok, err := s.issueEmailToken(ctx, u, store.PurposeReset, s.opts.ResetTokenTTL)
		if err != nil || !ok {
			return err
		}
		s.notify("password_reset", notify.Message{
			Template: "password_reset", To: u.Email,
			Data: map[string]string{"name": salutation(u), "reset_url": s.link("/reset", tok)},
		})
		return nil
	})
	s.renderMessage(w, r, http.StatusAccepted, "再設定の手順をお送りしました", Message{
		Code: "forgot_done",
		Body: []string{
			"登録されているアドレスであれば、パスワードを再設定するためのメールが届きます。リンクの有効期限は 1 時間です。",
			"数分たっても届かない場合は、迷惑メールのフォルダーも確認してください。",
		},
		Address: email,
		Links:   []Link{{Href: "/login", Label: "ログイン画面へ"}},
	}, nil)
}

func (s *Server) renderResetInvalid(w http.ResponseWriter, r *http.Request) {
	s.renderMessage(w, r, http.StatusBadRequest, "リンクが無効か、期限が切れています", Message{
		Code:  "token_invalid",
		Body:  []string{"再設定のリンクは一度しか使えず、有効期限は 1 時間です。もう一度、再設定のメールを送ってください。"},
		Links: []Link{{Href: "/forgot", Label: "再設定のメールを送る"}},
	}, nil)
}

// handleResetPage は再設定のリンクを受ける。トークンは署名付きの Cookie に移し、トークンを含まない /reset へ転送する。
func (s *Server) handleResetPage(w http.ResponseWriter, r *http.Request) {
	if raw, present := r.URL.Query()["token"]; present {
		noReferrer(w)
		if _, err := token.Hash(raw[0]); err != nil {
			s.clearCookie(w, s.resetCookie)
		} else {
			http.SetCookie(w, s.cookie(s.resetCookie, s.seal(sealReset, raw[0]), resetCookieMaxAge))
		}
		redirect(w, r, "/reset")
		return
	}
	if _, ok := s.resetToken(w, r); !ok {
		return
	}
	s.render(w, r, http.StatusOK, "reset", s.newPage(w, r, "新しいパスワード", "auth", nil))
}

// resetToken は Cookie の再設定トークンを読み、まだ使えるかを確かめる。使えなければ画面を出して false を返す。
func (s *Server) resetToken(w http.ResponseWriter, r *http.Request) ([32]byte, bool) {
	tok, ok := s.readSealed(r, s.resetCookie, sealReset)
	h, err := token.Hash(tok)
	if !ok || err != nil {
		s.clearCookie(w, s.resetCookie)
		s.renderResetInvalid(w, r)
		return h, false
	}
	valid, err := s.st.ResetTokenValid(r.Context(), h, s.now())
	if err != nil {
		s.internalError(w, r, err)
		return h, false
	}
	if !valid {
		s.clearCookie(w, s.resetCookie)
		s.renderResetInvalid(w, r)
		return h, false
	}
	return h, true
}

// handleReset は新しいパスワードを設定する。成功したら、セッションとトークンに加えてパスキーもすべて消し
// （乗っ取った側が足したパスキーで入り直せないように）、ロックが残らないようログインの失敗の記録も消す。
func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	h, ok := s.resetToken(w, r)
	if !ok {
		return
	}
	pass := r.PostFormValue("password")
	confirm := r.PostFormValue("password_confirm")
	f := NewForm()
	if m := validate.Password(pass); m != "" {
		f.Errors["password"] = m
	} else if pass != confirm {
		f.Errors["password_confirm"] = "確認のため、同じパスワードを入力してください"
	}
	if len(f.Errors) > 0 {
		p := s.newPage(w, r, "新しいパスワード", "auth", nil)
		p.Form = f
		s.render(w, r, http.StatusUnprocessableEntity, "reset", p)
		return
	}
	hash, err := s.opts.Hasher.Hash(r.Context(), pass)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	u, removed, err := s.st.ConsumeResetToken(r.Context(), h, hash, s.now())
	if errors.Is(err, store.ErrTokenInvalid) {
		s.clearCookie(w, s.resetCookie)
		s.renderResetInvalid(w, r)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if err := s.st.ClearLoginFailures(r.Context(), u.Email); err != nil {
		s.log.Warn("ログイン失敗の記録を消せませんでした", "user_id", u.ID, "err", err)
	}
	s.clearCookie(w, s.resetCookie)
	s.clearCookie(w, s.sessionCookie)
	s.log.Info("パスワードを再設定しました", "user_id", u.ID, "passkeys_removed", len(removed))
	if len(removed) > 0 {
		// 再設定の完了の知らせを兼ねる（心当たりがなければパスワードを変えるよう書いてある）
		s.notifyPasskeyChanged(u, "removed", removedPasskeysLabel(removed))
	}
	body := []string{
		"安全のため、すべての端末とサービスでログアウトしました。新しいパスワードでログインしてください。",
		"登録済みのパスキーはすべて削除しました。パスキーを使う場合は、ログインしたあと、アカウントの画面で登録し直してください。",
	}
	s.renderMessage(w, r, http.StatusOK, "パスワードを再設定しました", Message{
		Code:    "reset_done",
		Body:    body,
		Address: u.Email,
		Links:   []Link{{Href: "/login", Label: "ログイン"}},
	}, nil)
}

// removedPasskeysLabel は、再設定で消したパスキーを passkey_changed の passkey_name（100 文字まで）に収める。
func removedPasskeysLabel(names []string) string {
	all := names[0] + "（パスワードの再設定による削除）"
	if len(names) > 1 {
		all = fmt.Sprintf("%s（パスワードの再設定により %d 個すべて削除）", strings.Join(names, "、"), len(names))
	}
	if utf8.RuneCountInString(all) <= 100 {
		return all
	}
	return fmt.Sprintf("登録済みのパスキー %d 個すべて（パスワードの再設定による削除）", len(names))
}
