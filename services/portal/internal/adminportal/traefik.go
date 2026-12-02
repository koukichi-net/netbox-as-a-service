package adminportal

import "net/http"

// TraefikAuthzPath は Traefik の管理ページ（admin の入口の /traefik の下。deploy/traefik/naas.*.yml の
// naas-traefik-dashboard）の forwardAuth が問い合わせる経路。Traefik は edge 網から admin-portal:8080 へ直接呼ぶ。
// admin の入口から（管理者ポータルの経路を通って）直接開かれても、204・302・403 のどれかを返すだけで、何も見せない。
const TraefikAuthzPath = "/_authz/traefik"

// traefikDashboard はログインのあとに戻す先（固定。要求からは作らない）。
const traefikDashboard = "/traefik/dashboard/"

// withTraefikAuthz は TraefikAuthzPath だけを web.Server.ForwardAuth で受け、ほかは h へ渡す。
// 判定は画面と同じ（管理者ポータルのセッションと naas-admin のグループ）。セッションを延ばさず、Cookie も書かない。
// forwardAuth が付ける X-Forwarded-*（元の URL や接続元）は判定に使わない。
func (a *App) withTraefikAuthz(h http.Handler) http.Handler {
	authz := a.ForwardAuth(traefikDashboard)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == TraefikAuthzPath {
			authz.ServeHTTP(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}
