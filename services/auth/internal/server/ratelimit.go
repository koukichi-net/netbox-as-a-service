package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// 回数の上限の用途。同じ用途の経路は同じ窓で数える。
const (
	scopeLogin        = "login"         // POST /login（接続元 IP）
	scopePasskeyLogin = "passkey-login" // POST /passkeys/login/begin（接続元 IP）
	scopeAuthorize    = "authorize"     // /authorize（接続元 IP）
	scopeMail         = "mail"          // POST /signup、/forgot、/verify/resend（接続元 IP）
	scopeLoginEmail   = "login-email"   // POST /login（メールアドレス）
	scopeMailEmail    = "mail-email"    // POST /signup、/forgot、/verify/resend（宛先のメールアドレス）
)

// rateKey は IP アドレスを数える単位にする。IPv6 は利用者が /64 をまるごと持つことが多いので /64 で数える。
func rateKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	if a.Is6() && !a.Is4In6() {
		if p, err := a.Prefix(64); err == nil {
			return p.String()
		}
	}
	return a.String()
}

// hit は scope と subject の窓の回数を 1 増やし、上限を超えていれば ok=false と、窓が終わるまでの時間を返す。
// limit が 0 なら数えない。
func (s *Server) hit(ctx context.Context, scope, subject string, limit int) (bool, time.Duration, error) {
	if limit <= 0 {
		return true, 0, nil
	}
	win := s.opts.RateLimits.Window
	now := s.now()
	start := now.Truncate(win)
	n, err := s.st.HitRateLimit(ctx, sha256.Sum256([]byte(scope+"\x00"+subject)), start)
	if err != nil {
		return false, 0, err
	}
	if n > limit {
		return false, start.Add(win).Sub(now), nil
	}
	return true, 0, nil
}

// limitIP は接続元 IP ごとの上限を確かめてからハンドラーを呼ぶ。超えていれば 429 を返す
// （画面には HTML、/passkeys/ には JSON）。
func (s *Server) limitIP(scope string, limit int, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok, retry, err := s.hit(r.Context(), scope, rateKey(s.clientIP(r)), limit)
		if err != nil {
			s.limitError(w, r, err)
			return
		}
		if !ok {
			s.log.Info("接続元 IP ごとの回数の上限を超えました", "scope", scope, "remote", s.clientIP(r))
			s.tooManyRequests(w, r, retry)
			return
		}
		next(w, r)
	}
}

// limitEmail はメールアドレスごとの上限を確かめる。超えていれば 429 の画面を出して false を返す。
// 登録の有無にかかわらず同じように数えるので、応答から登録の有無は分からない。
func (s *Server) limitEmail(w http.ResponseWriter, r *http.Request, scope, email string, limit int) bool {
	ok, retry, err := s.hit(r.Context(), scope, email, limit)
	if err != nil {
		s.limitError(w, r, err)
		return false
	}
	if !ok {
		s.log.Info("メールアドレスごとの回数の上限を超えました", "scope", scope)
		s.tooManyRequests(w, r, retry)
		return false
	}
	return true
}

func (s *Server) limitError(w http.ResponseWriter, r *http.Request, err error) {
	if strings.HasPrefix(r.URL.Path, "/passkeys/") {
		s.jsonInternalError(w, r, err)
		return
	}
	s.internalError(w, r, err)
}

// retryAfter は Retry-After を付け、待つ時間を分単位（切り上げ）で返す。
func retryAfter(w http.ResponseWriter, d time.Duration) int {
	secs := max(int(d.Seconds())+1, 1)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	return (secs + 59) / 60
}

// tooManyRequests は 429 を返す。
func (s *Server) tooManyRequests(w http.ResponseWriter, r *http.Request, d time.Duration) {
	mins := retryAfter(w, d)
	wait := fmt.Sprintf("%d 分ほど待ってから、もう一度お試しください。", mins)
	if strings.HasPrefix(r.URL.Path, "/passkeys/") {
		writeError(w, http.StatusTooManyRequests, "too_many_requests", "操作が続いたため、受け付けを一時的に止めています。"+wait, nil)
		return
	}
	s.renderMessage(w, r, http.StatusTooManyRequests, "しばらく時間をおいてください", Message{
		Code: "too_many_requests",
		Body: []string{
			"短い時間に同じ操作が続いたため、受け付けを一時的に止めています。",
			wait,
		},
		Links: []Link{{Href: "/login", Label: "ログイン画面へ"}},
	}, nil)
}
