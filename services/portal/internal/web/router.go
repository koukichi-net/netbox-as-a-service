package web

import (
	"net/http"
	"strings"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/telemetry"
)

// Route は登録した経路（試験で全経路を回すのに使う）。
type Route struct {
	Pattern string // "GET /instances/{id}" など
	Public  bool   // ログインなしで通す例外
}

// Router は経路を登録する。既定ではログイン（admin-portal では RequiredGroup も）を求め、
// 例外は Public で明示する。POST の経路には CSRF の検査を付ける。
type Router struct {
	s      *Server
	mux    *http.ServeMux
	routes []Route
	// fresh は userinfo の覚えた結果を使わずにログインを確かめる経路（パターン）。
	fresh map[string]bool
}

type routeOptions struct {
	fresh   bool
	keep    []string
	maxBody int64
}

// RouteOption は Handle で登録する経路の扱いを変える。
type RouteOption func(*routeOptions)

// Fresh は、userinfo の覚えた結果（30 秒）を使わずにログインを確かめる。
// フォームを開いた時点でログイン切れに気づけるよう、入力のある画面の GET に付ける（状態を変える POST は常にそうする）。
func Fresh() RouteOption { return func(o *routeOptions) { o.fresh = true } }

// KeepForm は、ログインが切れていたときに fields の入力を預かり、ログインし直したあとの同じパスの画面で
// PopDraft で取り出せるようにする（POST の経路に付ける）。
func KeepForm(fields ...string) RouteOption {
	return func(o *routeOptions) { o.keep = append(o.keep, fields...) }
}

// MaxBody は POST の本文の上限（バイト）を変える。既定は DefaultMaxBody。
// 設定ファイルや ACL のように、大きなテキストを貼り付けるフォームに付ける。
func MaxBody(n int64) RouteOption { return func(o *routeOptions) { o.maxBody = n } }

// NewRouter は /healthz・/readyz・静的ファイルを例外として登録した Router を作る。
func (s *Server) NewRouter() *Router {
	rt := &Router{s: s, mux: http.NewServeMux(), fresh: map[string]bool{}}
	s.Health(rt.mux)
	rt.mux.Handle("GET /static/", s.Static())
	rt.routes = append(rt.routes, Route{"GET /healthz", true}, Route{"GET /readyz", true}, Route{"GET /static/", true})
	return rt
}

// Public はログインなしで通す経路を登録する（ログイン、callback、ログアウトなどの例外だけに使う）。
func (rt *Router) Public(pattern string, h http.HandlerFunc) {
	rt.mux.HandleFunc(pattern, h)
	rt.routes = append(rt.routes, Route{pattern, true})
}

// Handle はログインが要る経路を登録する。POST なら CSRF も確かめ、userinfo の覚えた結果を使わずにログインを確かめる。
func (rt *Router) Handle(pattern string, h http.HandlerFunc, opts ...RouteOption) {
	if rt.s.Portal == PortalSite {
		// ログインの無い入口に、ログインが要る経路を足さない（足すと OIDC の無い Server で落ちる）
		panic("web: PortalSite has no login; use Public for " + pattern)
	}
	var o routeOptions
	for _, opt := range opts {
		opt(&o)
	}
	if strings.HasPrefix(pattern, http.MethodPost+" ") {
		h = rt.s.postLimit(h, o.maxBody)
		o.fresh = true
	}
	if o.fresh {
		rt.fresh[pattern] = true
	}
	rt.mux.HandleFunc(pattern, rt.s.requireLogin(h, o.keep, o.maxBody))
	rt.routes = append(rt.routes, Route{pattern, false})
}

// Routes は登録した経路を返す。
func (rt *Router) Routes() []Route { return append([]Route(nil), rt.routes...) }

// Handler は登録した経路に、見つからないときの 404 と共通の処理（Wrap）を足した http.Handler を返す。
func (rt *Router) Handler() http.Handler {
	rt.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { rt.s.RenderError(w, r, http.StatusNotFound) })
	h := rt.s.wrap(rt.mux, func(r *http.Request) bool {
		_, pattern := rt.mux.Handler(r)
		return rt.fresh[pattern]
	})
	// 利用者のブラウザーから要求を受ける入口なので、届いた traceparent は使わない
	return telemetry.PublicHTTPHandler(rt.mux, h, skipSpan)
}

// skipSpan は span を作らない経路：ヘルスチェック、静的ファイル、画面のポーリング（構築の進み具合を
// 数秒おきに聞く GET …/status）、どの経路にも合わない要求。呼び出し先（tenant など）でも span を作らない。
func skipSpan(pattern string) bool {
	switch pattern {
	case "GET /healthz", "GET /readyz", "GET /static/", "/":
		return true
	}
	return strings.HasPrefix(pattern, http.MethodGet+" ") && strings.HasSuffix(pattern, "/status")
}
