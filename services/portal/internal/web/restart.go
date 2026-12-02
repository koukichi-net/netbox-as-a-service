package web

import (
	"context"
	"net/http"
	"strconv"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

// インスタンスの再起動（design.md 9 章、haas-design.md 6.1・6.2）。3 つのポータルが同じ流れ（ServeRestart）を使う：
// 詳細（稼働中）の「再起動する」→ GET …/restart で確認の画面 → POST …/restart で tenant（haas-tenant）の restart を呼ぶ。
// インスタンスを読むことと持ち主の確認（利用者ポータルは owned）は、呼ぶ側のハンドラーが ServeRestart の前に行う。

// RestartTarget は再起動するインスタンス。Base は詳細の画面の URL（/instances/<id>、管理者ポータルの HaaS は /haas/instances/<id>）。
// Page は確認の画面の Page を作る（429 で出し直すときにも使う）。Restart は tenant（haas-tenant）の restart を呼ぶ。
type RestartTarget struct {
	Inst    api.Instance
	Base    string
	Admin   bool
	Page    func() *Page
	Restart func(ctx context.Context) error
}

// RestartWaitMinutes は、待つ秒数を画面に出す分にする（切り上げ。1 秒でも 1 分）。秒数が分からなければ 0。
func RestartWaitMinutes(seconds int) int {
	if seconds <= 0 {
		return 0
	}
	return (seconds + 59) / 60
}

// WaitDuration は、待つ秒数（Retry-After。最大 1 日）を画面に出す長さにする。60 秒未満は秒（「30 秒」）、
// 60 分までは分（「2 分」）、それより長ければ時間（「24 時間」）。分と時間は切り上げ。秒数が分からなければ空。
// 「あと 」と「ほど」で挟んで使う（HaaS の設定の変更・作り直しの 429。再起動の 429 は RestartCooldownMessage）。
func WaitDuration(seconds int) string {
	if seconds <= 0 {
		return ""
	}
	if seconds < 60 {
		return strconv.Itoa(seconds) + " 秒"
	}
	n := RestartWaitMinutes(seconds)
	if n > 60 {
		return strconv.Itoa((n+59)/60) + " 時間"
	}
	return strconv.Itoa(n) + " 分"
}

// RestartCooldownMessage は 429 restart_cooldown のときに確認の画面に出す文。待ちは 60 分までは分で、
// それより長ければ時間で出す（どちらも切り上げ。待つ時間は tenant の RESTART_COOLDOWN_SECONDS で変わる）。
func RestartCooldownMessage(seconds int) string {
	n := RestartWaitMinutes(seconds)
	switch {
	case n <= 0:
		return Message(api.CodeRestartCooldown)
	case n > 60:
		return "前の再起動から時間がたっていません。あと " + strconv.Itoa((n+59)/60) + " 時間ほどで再起動できます"
	}
	return "前の再起動から時間がたっていません。あと " + strconv.Itoa(n) + " 分ほどで再起動できます"
}

// ServeRestart は GET …/restart（確認の画面）と POST …/restart（再起動）を受ける。呼ぶ側が持ち主を確かめたあとに呼ぶ。
//   - 稼働中でなければ、tenant を呼ばずに invalid_state のお知らせを出して詳細へ戻す
//   - GET は確認の画面を出す。POST は t.Restart を呼び、受け付けたら詳細へ戻して「再起動を始めました」を出す
//   - 409 は invalid_state のお知らせを出して詳細へ戻す。429 は確認の画面を出し直し、あと何分で再起動できるかを出す
//   - 404 はそのまま 404、それ以外（tenant に届かないなど）は UpstreamError
func (s *Server) ServeRestart(w http.ResponseWriter, r *http.Request, t RestartTarget) {
	if t.Inst.Status != api.StatusRunning {
		s.SetFlash(w, "invalid_state", "")
		Redirect(w, r, t.Base)
		return
	}
	if r.Method != http.MethodPost {
		s.renderRestart(w, r, http.StatusOK, t, nil)
		return
	}
	err := t.Restart(r.Context())
	switch code := api.CodeOf(err); {
	case err == nil:
		s.SetFlash(w, "restarting", "")
		Redirect(w, r, t.Base)
	case code == "invalid_state":
		s.SetFlash(w, "invalid_state", "")
		Redirect(w, r, t.Base)
	case code == api.CodeRestartCooldown:
		f := NewForm(nil)
		f.Message, f.Code = RestartCooldownMessage(api.RetryAfterOf(err)), code
		s.renderRestart(w, r, http.StatusTooManyRequests, t, f)
	case api.IsNotFound(err):
		s.RenderError(w, r, http.StatusNotFound)
	default:
		s.UpstreamError(w, r, err)
	}
}

// renderRestart は再起動の確認の画面を出す。f があれば、その誤り（429 など）を画面の上に出す。
func (s *Server) renderRestart(w http.ResponseWriter, r *http.Request, status int, t RestartTarget, f *Form) {
	p := t.Page()
	if f != nil {
		p.Form = f
	}
	p.Title = restartNoun(p.Product) + " を再起動する"
	p.Data = map[string]any{"I": t.Inst, "Back": t.Base, "Action": t.Base + "/restart", "Admin": t.Admin}
	s.Render(w, r, status, "restart", p)
}

// restartNoun は製品の名前（画面の見出しに使う）。
func restartNoun(product string) string {
	if product == ProductHaaS {
		return "Headscale"
	}
	return "NetBox"
}
