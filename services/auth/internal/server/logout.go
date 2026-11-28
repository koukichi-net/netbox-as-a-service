package server

import (
	"net/http"
	"net/url"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/clients"
)

// ---- ログアウト ----

// postLogoutTarget はログアウト後の戻り先として rp を使ってよいかを確かめる。
// 使えるのは、いずれかのクライアントに登録した post_logout_redirect_uri（state を足したものを含む）と、
// auth 自身のログアウト済みの画面だけ。
func (s *Server) postLogoutTarget(rp string) (string, bool) {
	if rp == "" {
		return "", false
	}
	if rp == s.opts.Issuer+"/logged-out" {
		return "/logged-out", true
	}
	u, err := url.Parse(rp)
	if err != nil {
		return "", false
	}
	q := u.Query()
	q.Del("state")
	u.RawQuery = q.Encode()
	if s.opts.Clients.IsPostLogoutURI(u.String()) {
		return rp, true
	}
	return "", false
}

func (s *Server) handleLogoutPage(w http.ResponseWriter, r *http.Request) {
	_, u, ok, err := s.currentSession(r)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	q := r.URL.Query()
	if !ok {
		// ログインしていなければ確かめることはない
		if to, valid := s.postLogoutTarget(q.Get("rp")); valid {
			redirect(w, r, to)
			return
		}
		redirect(w, r, "/logged-out")
		return
	}
	p := s.newPage(w, r, "ログアウト", "auth", &u)
	data := map[string]string{"RP": "", "Next": ""}
	if to, valid := s.postLogoutTarget(q.Get("rp")); valid {
		data["RP"] = q.Get("rp")
		// ログアウトのあと、この要求の戻り先（登録済みの post_logout_redirect_uri）へ転送される
		p.formAction = []string{clients.Origin(to)}
	}
	p.Data = data
	s.render(w, r, http.StatusOK, "logout", p)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	se, _, ok, err := s.currentSession(r)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if ok {
		if err := s.st.DeleteSession(r.Context(), se.ID); err != nil {
			s.internalError(w, r, err)
			return
		}
		s.log.Info("ログアウトしました", "user_id", se.UserID)
	}
	s.clearCookie(w, s.sessionCookie)
	if to, valid := s.postLogoutTarget(r.PostFormValue("rp")); valid {
		redirect(w, r, to)
		return
	}
	redirect(w, r, safeNext(r.PostFormValue("next"), "/logged-out"))
}

func (s *Server) handleLoggedOut(w http.ResponseWriter, r *http.Request) {
	s.renderMessage(w, r, http.StatusOK, "ログアウトしました", Message{
		Code:  "logged_out",
		Body:  []string{"この端末でのログインを終えました。同じログインを使っていたサービスも、次に操作したときにログアウトされます。"},
		Links: []Link{{Href: "/login", Label: "もう一度ログイン"}},
	}, nil)
}
