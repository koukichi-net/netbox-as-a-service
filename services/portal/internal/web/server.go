// Package web は user-portal と admin-portal が共有する土台
// （テンプレート、セッション、CSRF、セキュリティヘッダー、静的ファイル）。
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/telemetry"
)

//go:embed assets/static assets/templates/*/*.html
var assets embed.FS

const (
	PortalUser  = "user"
	PortalAdmin = "admin"
	// PortalSite はドメインの頂点の入口（site-portal）。ログインが無く、Cookie もセッションも使わない。
	// OIDC と SessionKey は要らない（渡しても使わない）。経路は Router.Public だけで登録する。
	PortalSite = "site"
)

// 製品（Options.Product）。利用者ポータルは製品ごとに 1 つ動かし、土台（セッション、CSRF、部品、CSS）は共有する。
const (
	ProductNaaS = "naas"
	ProductHaaS = "haas"
)

// Brand は画面に出すサービスの名前。
type Brand struct {
	Name  string // 正式な名前（NetBox as a Service）
	Short string // 狭い画面で使う短い名前（NaaS）
}

// Brands は製品ごとの名前。
var Brands = map[string]Brand{
	ProductNaaS: {Name: "NetBox as a Service", Short: "NaaS"},
	ProductHaaS: {Name: "Headscale as a Service", Short: "HaaS"},
}

// AdminGroup は NaaS の管理者のグループ（auth の groups クレーム）。
const AdminGroup = "naas-admin"

type Options struct {
	Portal string // PortalUser か PortalAdmin
	// Product は利用者ポータルの製品（空なら ProductNaaS）。ProductHaaS は Portal が PortalUser のときだけ使える。
	// Cookie の名前、暗号化の用途の名前、画面のテンプレートの置き場が製品ごとに分かれる。
	Product string
	OIDC    *oidcrp.Client
	// SessionKey はセッションとログイン前の状態の Cookie の暗号化、CSRF の鍵の元（32 バイト以上）。
	SessionKey   []byte
	CookieSecure bool
	// PublicURL は自分の公開 URL（末尾の / なし）。
	PublicURL    string
	BaseDomain   string
	SupportEmail string
	Logger       *slog.Logger
	// RequiredGroup があれば、そのグループの人だけを通す（admin-portal は naas-admin）。
	RequiredGroup string
	// Ready は /readyz で呼ぶ確認。nil なら常に成功。
	Ready func(ctx context.Context) error
	// Now は現在時刻（テスト用。nil なら time.Now）。
	Now func() time.Time
}

type Server struct {
	Options
	sessionCookie string
	loginCookie   string
	flashCookie   string
	draftCookie   string
	sessionSealer *sealer
	loginSealer   *sealer
	draftSealer   *sealer
	csrfKey       []byte
	cache         infoCache
	csp           string
	pages         map[string]*template.Template
	assetV        string
	static        fs.FS
	// tmplDirs は画面のテンプレートを読む場所（後ろほど優先。同じ名前の画面は後ろのものを使う）。
	// partialDirs は部品（_*.html）を読む場所。
	tmplDirs    []string
	partialDirs []string
	// cookieBase は Cookie の名前の頭（naas_、naas_admin_、haas_。本番は __Host- が付く）。
	cookieBase string
	// brand は画面に出す名前（Brands[Product]。PortalSite は PublicURL のホスト名）。
	brand Brand
}

func New(o Options) (*Server, error) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	o.PublicURL = strings.TrimRight(o.PublicURL, "/")
	if o.Portal == PortalSite {
		return newSite(o)
	}
	if o.OIDC == nil {
		return nil, errors.New("OIDC is required")
	}
	if len(o.SessionKey) < 32 {
		return nil, errors.New("SessionKey must be at least 32 bytes")
	}
	if o.Product == "" {
		o.Product = ProductNaaS
	}
	s := &Server{Options: o}
	s.brand = Brands[o.Product]
	var base string
	// scope は暗号化と CSRF の鍵を導くときの用途の名前（製品やポータルが違えば、同じ鍵でも別の値になる）。
	scope := o.Portal
	switch o.Portal {
	case PortalUser:
		base = "naas_"
		s.tmplDirs, s.partialDirs = []string{"shared", "user"}, []string{"shared", "user"}
	case PortalAdmin:
		base = "naas_admin_"
		s.tmplDirs, s.partialDirs = []string{"shared", "admin"}, []string{"shared", "admin"}
	default:
		return nil, fmt.Errorf("unknown portal %q", o.Portal)
	}
	switch o.Product {
	case ProductNaaS:
	case ProductHaaS:
		if o.Portal != PortalUser {
			return nil, fmt.Errorf("product %q is only for the user portal", o.Product)
		}
		// HaaS の利用者ポータルは、枠（user/_shell.html）を NaaS と共有し、画面は haas/ に置く。
		base, scope = "haas_", "haas-user"
		s.tmplDirs, s.partialDirs = []string{"shared", "haas"}, []string{"shared", "user", "haas"}
	default:
		return nil, fmt.Errorf("unknown product %q", o.Product)
	}
	// 本番（COOKIE_SECURE=true）は __Host- を付け、同じ登録ドメインのテナントから上書きされないようにする。
	if o.CookieSecure {
		base = "__Host-" + base
	}
	s.cookieBase = base
	s.sessionCookie, s.loginCookie, s.flashCookie, s.draftCookie = base+"session", base+"login", base+"flash", base+"draft"
	var err error
	if s.sessionSealer, err = newSealer(o.SessionKey, scope+"/session"); err != nil {
		return nil, err
	}
	if s.loginSealer, err = newSealer(o.SessionKey, scope+"/login"); err != nil {
		return nil, err
	}
	if s.draftSealer, err = newSealer(o.SessionKey, scope+"/draft"); err != nil {
		return nil, err
	}
	if s.csrfKey, err = deriveKey(o.SessionKey, scope+"/csrf"); err != nil {
		return nil, err
	}
	// ログアウトのフォームは auth の end_session へ転送されるので、form-action に auth のオリジンを足す。
	formAction := "'self'"
	if u, err := url.Parse(o.OIDC.Issuer()); err == nil && u.Host != "" {
		formAction += " " + u.Scheme + "://" + u.Host
	}
	s.csp = cspWith(formAction)
	if err := s.loadAssets(); err != nil {
		return nil, err
	}
	return s, nil
}

// newSite は PortalSite の Server を作る。セッション、CSRF、お知らせの Cookie の鍵を持たない
// （wrap と NewPage はどれも PortalSite では使わない）。CSP の form-action は 'self' だけ。
func newSite(o Options) (*Server, error) {
	u, err := url.Parse(o.PublicURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("PublicURL must be an absolute http(s) URL")
	}
	o.Product, o.OIDC, o.SessionKey, o.RequiredGroup = "", nil, nil, ""
	s := &Server{Options: o}
	s.brand = Brand{Name: u.Host, Short: u.Host}
	s.tmplDirs, s.partialDirs = []string{"shared", "site"}, []string{"shared", "site"}
	s.csp = cspWith("'self'")
	if err := s.loadAssets(); err != nil {
		return nil, err
	}
	return s, nil
}

func cspWith(formAction string) string {
	return "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; form-action " +
		formAction + "; frame-ancestors 'none'; base-uri 'none'"
}

// loadAssets は静的ファイルの版を求め、テンプレートを読む。
func (s *Server) loadAssets() error {
	st, err := fs.Sub(assets, "assets/static")
	if err != nil {
		return err
	}
	s.static = st
	if s.assetV, err = hashFS(st); err != nil {
		return err
	}
	return s.parseTemplates()
}

func hashFS(f fs.FS) (string, error) {
	h := sha256.New()
	var names []string
	err := fs.WalkDir(f, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			names = append(names, p)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(names)
	for _, n := range names {
		b, err := fs.ReadFile(f, n)
		if err != nil {
			return "", err
		}
		h.Write([]byte(n))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:10], nil
}

func (s *Server) parseTemplates() error {
	s.pages = map[string]*template.Template{}
	var partials []string
	for _, d := range s.partialDirs {
		partials = append(partials, "assets/templates/"+d+"/_*.html")
	}
	// 共有の画面（shared/*.html）と、ポータルごとの画面。同じ名前ならポータルのものを使う。
	for _, d := range s.tmplDirs {
		dir := "assets/templates/" + d
		entries, err := fs.ReadDir(assets, dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasPrefix(name, "_") || !strings.HasSuffix(name, ".html") {
				continue
			}
			t, err := template.New(name).Funcs(s.funcs()).ParseFS(assets, append(partials, dir+"/"+name)...)
			if err != nil {
				return fmt.Errorf("template %s: %w", name, err)
			}
			s.pages[strings.TrimSuffix(name, ".html")] = t
		}
	}
	return nil
}

// CurrentTime は現在時刻（Options.Now があればそれを使う。試験で時計を進めるため）。
func (s *Server) CurrentTime() time.Time { return s.now() }

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// CookieNames はセッション、ログイン前の状態、お知らせの Cookie の名前を返す（テスト用）。
func (s *Server) CookieNames() (session, login, flash string) {
	return s.sessionCookie, s.loginCookie, s.flashCookie
}

// DraftCookieName は、ログインが切れたときに入力を預かる Cookie の名前を返す（テスト用）。
func (s *Server) DraftCookieName() string { return s.draftCookie }

// Page はすべての画面に渡す値。
type Page struct {
	Title  string
	Portal string
	Viewer *Viewer
	// IDURL は auth の公開 URL（アカウントの画面や登録の画面へのリンクに使う）。
	IDURL      string
	CSRF       string
	Flash      *Flash
	Nav        string
	BaseDomain string
	AssetV     string
	Support    string
	// PollURL と PollSig があると、5 秒おきに状態を取り直す。
	PollURL string
	PollSig string
	Form    *Form
	Data    any
	// Counts は管理者ポータルの左の一覧に出す件数。
	Counts map[string]int
	// Brand は画面に出すサービスの名前。Product は画面の製品（管理者ポータルでは、いま見ている製品）。
	Brand   Brand
	Product string
	// Products は管理者ポータルの製品の切り替え（HaaS を使わないときは空で、切り替えを出さない）。
	Products []ProductLink
	// ReplaceURL があると、画面の JS がアドレスバーの URL をこれに置き換える（作ったキーを一度だけ見せた画面を、
	// 読み直したときに同じ POST を送り直さず、キーの無い画面を開くようにする）。
	ReplaceURL string
}

// ProductLink は管理者ポータルの製品の切り替えの 1 つ。
type ProductLink struct {
	Key     string // ProductNaaS / ProductHaaS
	Label   string
	Href    string
	Pending int // 承認待ちの件数
	Current bool
}

// NewPage は共通の値を詰めた Page を作る。
func (s *Server) NewPage(w http.ResponseWriter, r *http.Request, title, nav string) *Page {
	p := &Page{
		Title:      title,
		Portal:     s.Portal,
		Viewer:     ViewerFrom(r.Context()),
		Nav:        nav,
		BaseDomain: s.BaseDomain,
		AssetV:     s.assetV,
		Support:    s.SupportEmail,
		Form:       NewForm(nil),
		Brand:      s.brand,
		Product:    s.Product,
	}
	// PortalSite はログインもお知らせの Cookie も持たない
	if s.Portal != PortalSite {
		p.IDURL = s.OIDC.Issuer()
		p.CSRF = s.csrfToken(r)
		p.Flash = s.popFlash(w, r)
	}
	return p
}

// Render はページを描画する。
func (s *Server) Render(w http.ResponseWriter, r *http.Request, status int, name string, p *Page) {
	t, ok := s.pages[name]
	if !ok {
		s.Logger.Error("template not found", "name", name)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if p.Form != nil {
		p.Form.foldHidden()
	}
	var buf bytes.Buffer
	// テンプレートの実行を span にする（属性は画面の名前だけ。name はコードに書いた固定の名前で、pages にあるものに限る）
	_, span := telemetry.StartSpan(r.Context(), "template.render", attribute.String("template.name", name))
	err := t.ExecuteTemplate(&buf, "layout", p)
	telemetry.End(span, err)
	if err != nil {
		s.Logger.Error("template execute", "name", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// RenderError はエラー画面を出す。
func (s *Server) RenderError(w http.ResponseWriter, r *http.Request, status int) {
	title, msg := "エラー", ""
	switch status {
	case http.StatusNotFound:
		title, msg = "ページが見つかりません", "URL が正しいか確かめてください。削除されたか、表示する権限がない可能性があります。"
	case http.StatusForbidden:
		title, msg = "操作を受け付けられませんでした", "画面を開き直してから、もう一度お試しください。長いあいだ開いたままだった画面では、この表示になることがあります。"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		title, msg = "一時的に表示できません", "内部のサービスに接続できませんでした。しばらくしてから、もう一度お試しください。"
	case http.StatusMethodNotAllowed:
		title, msg = "この操作はできません", "画面のボタンから操作してください。"
	default:
		msg = "問題が発生しました。しばらくしてから、もう一度お試しください。"
	}
	p := s.NewPage(w, r, title, "")
	p.Data = map[string]any{"Status": status, "Message": msg}
	s.Render(w, r, status, "error", p)
}

// UpstreamError は相手のサービスのエラーを画面に変える（404 はそのまま 404）。
func (s *Server) UpstreamError(w http.ResponseWriter, r *http.Request, err error) {
	if api.IsNotFound(err) {
		s.RenderError(w, r, http.StatusNotFound)
		return
	}
	if api.CodeOf(err) == "forbidden" {
		// 上流がこのポータルのトークンに許していない操作。設定の誤りなので記録しておく。
		s.Logger.Error("upstream forbidden", "path", r.URL.Path, "err", err)
		p := s.NewPage(w, r, "この操作は許可されていません", "")
		p.Data = map[string]any{"Status": http.StatusForbidden, "Message": Message("forbidden")}
		s.Render(w, r, http.StatusForbidden, "error", p)
		return
	}
	s.Logger.ErrorContext(r.Context(), "upstream", "path", r.URL.Path, "err", err)
	s.RenderError(w, r, http.StatusBadGateway)
}

// Redirect は 303 で移動する。
func Redirect(w http.ResponseWriter, r *http.Request, to string) {
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// Static は埋め込んだ静的ファイルを返す。
func (s *Server) Static() http.Handler {
	fsrv := http.StripPrefix("/static/", http.FileServerFS(s.static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("v") == s.assetV {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=300")
		}
		fsrv.ServeHTTP(w, r)
	})
}

// Health は /healthz と /readyz を登録する。
func (s *Server) Health(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if s.Ready != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			if err := s.Ready(ctx); err != nil {
				s.Logger.Warn("not ready", "err", err)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"status":"unavailable"}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
}

// Wrap はすべての応答にかける共通処理（セキュリティヘッダー、セッションの読み込み、ログ、panic の回収）。
func (s *Server) Wrap(h http.Handler) http.Handler { return s.wrap(h, nil) }

// wrap は Wrap の本体。fresh が真を返す要求では、userinfo の覚えた結果を使わずにログインを確かめる。
func (s *Server) wrap(h http.Handler, fresh func(*http.Request) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		setSecurityHeaders(sw.Header(), s.csp, s.CookieSecure)
		defer func() {
			if rec := recover(); rec != nil {
				s.Logger.ErrorContext(r.Context(), "panic", "path", r.URL.Path, "panic", fmt.Sprint(rec))
				if !sw.wrote {
					s.RenderError(sw, r, http.StatusInternalServerError)
				}
			}
			if !strings.HasPrefix(r.URL.Path, "/static/") && r.URL.Path != "/healthz" {
				s.Logger.InfoContext(r.Context(), "http", "method", r.Method, "path", r.URL.Path, "status", sw.status,
					"ms", time.Since(start).Milliseconds())
			}
		}()
		if s.Portal != PortalSite && !strings.HasPrefix(r.URL.Path, "/static/") && r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
			r = s.loadSession(sw, r, fresh != nil && fresh(r))
		}
		h.ServeHTTP(sw, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.wrote = true
	}
	return w.ResponseWriter.Write(b)
}

func setSecurityHeaders(h http.Header, csp string, secure bool) {
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
	if secure {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
}

// AssetPath はキャッシュを効かせるための版付きパスを返す。
func (s *Server) AssetPath(p string) string {
	return path.Join("/static", p) + "?v=" + s.assetV
}
