package web

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
)

// AuthzResult は ForwardAuth の判定の結果。
type AuthzResult int

const (
	AuthzOK          AuthzResult = iota // 必要なグループに入った人のログイン中のセッション
	AuthzLogin                          // セッションが無い・壊れている・期限切れ・失効した（ログインし直す）
	AuthzForbidden                      // ログインしているが、必要なグループに入っていない
	AuthzUnavailable                    // auth に繋がらず確かめられない
)

// Authorize は Cookie のセッションを、画面と同じ確かめ方（loadSession と同じ順：Cookie の復号と期限、
// userinfo、sub の一致、RequiredGroup）で判定する。loadSession と違い、応答には何も書かない
// （Cookie を消さない、延ばさない、フラッシュを読まない）。userinfo の覚えた結果（30 秒）は使う。
// 要求の Host や X-Forwarded-* は見ない。sub は、判定に使ったセッションの利用者（OIDC の sub。無ければ空）。
func (s *Server) Authorize(r *http.Request) (result AuthzResult, sub string) {
	sess, _ := s.readSession(r)
	if sess == nil {
		return AuthzLogin, ""
	}
	info, err := s.userinfo(r.Context(), sess.AccessToken, false)
	if err != nil {
		if errors.Is(err, oidcrp.ErrInvalidToken) {
			return AuthzLogin, ""
		}
		s.Logger.ErrorContext(r.Context(), "forward auth: userinfo", "err", err)
		return AuthzUnavailable, ""
	}
	if info.Subject != sess.Subject {
		return AuthzLogin, ""
	}
	if !slices.Contains(info.Groups, s.RequiredGroup) {
		return AuthzForbidden, info.Subject
	}
	return AuthzOK, info.Subject
}

// allowLogEvery は、通した（204）ことをログに残す間隔（利用者ごと）。ダッシュボードは数秒おきに API を読むので、
// 要求ごとには残さず、誰がいつごろ見ていたかを後から追える程度にする。
const allowLogEvery = 5 * time.Minute

// allowLogMax は、最後に残した時刻を覚えておく利用者の数の上限。超えたら古いものを消し、それでも多ければ全部忘れる
// （忘れても、次の要求でもう 1 行残るだけ）。
const allowLogMax = 1024

// allowLog は利用者ごとに、通したことを最後にログに残した時刻を覚える。
type allowLog struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// due は、sub について今ログに残すべきなら true を返し、時刻を覚える。
func (l *allowLog) due(sub string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.last[sub]; ok && now.Sub(t) < allowLogEvery && !now.Before(t) {
		return false
	}
	if l.last == nil {
		l.last = map[string]time.Time{}
	}
	if _, ok := l.last[sub]; !ok && len(l.last) >= allowLogMax {
		for k, t := range l.last {
			if now.Sub(t) >= allowLogEvery || now.Before(t) {
				delete(l.last, k)
			}
		}
		if len(l.last) >= allowLogMax {
			clear(l.last)
		}
	}
	l.last[sub] = now
	return true
}

// ForwardAuth は Traefik の forwardAuth から呼ばれる認可の経路を返す（管理者ポータルと同じオリジンに置いた
// Traefik の管理ページなど、このポータルの外のページを、このポータルの管理者のログインで守る）。
//
//   - 必要なグループに入った人のセッション：204（本文なし）。Traefik は元の要求を先へ通す
//   - セッションが無い・切れた：302 で <PublicURL>/login?next=<next> へ。forwardAuth は 2xx 以外の応答をそのまま
//     ブラウザーへ返すので、ログインのあと next へ戻る。next は呼び出し側が決めた固定のパスで、要求からは作らない。
//     Location は絶対 URL にする（Traefik は相対の Location を、問い合わせ先（http://admin-portal:8080）から解決して返すため）。
//     ホスト名は設定の PublicURL で、要求の Host や X-Forwarded-Host からは作らない
//   - グループに入っていない：403（sub を Warn で残す）
//   - auth に繋がらない：503
//   - GET と HEAD のほか：405
//
// 通したことは、利用者ごとに allowLogEvery に 1 回だけ sub を Info で残す。Cookie やトークンはログに出さない。
// どの応答にも Set-Cookie を付けない。RequiredGroup の無い Server（利用者ポータル）では使えない。
func (s *Server) ForwardAuth(next string) http.Handler {
	if s.RequiredGroup == "" {
		panic("web: ForwardAuth needs RequiredGroup")
	}
	if SafeNext(next) != next {
		panic("web: ForwardAuth: unsafe next " + next)
	}
	login := s.PublicURL + "/login?next=" + url.QueryEscape(next)
	var allowed allowLog
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.Set("Allow", "GET, HEAD")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		result, sub := s.Authorize(r)
		switch result {
		case AuthzOK:
			if allowed.due(sub, s.now()) {
				s.Logger.InfoContext(r.Context(), "forward auth: allowed", "sub", sub, "next", next)
			}
			w.WriteHeader(http.StatusNoContent)
		case AuthzLogin:
			h.Set("Location", login)
			w.WriteHeader(http.StatusFound)
		case AuthzForbidden:
			s.Logger.WarnContext(r.Context(), "forward auth: forbidden", "sub", sub)
			h.Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("管理者の権限がありません\n"))
		default:
			h.Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("一時的に確かめられません\n"))
		}
	})
}
