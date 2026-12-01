package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

//go:embed assets/static assets/templates/*.html
var assets embed.FS

var jst = time.FixedZone("JST", 9*60*60)

// ui は埋め込んだテンプレートと静的ファイル。
type ui struct {
	brand  string
	pages  map[string]*template.Template
	static fs.FS
	assetV string
}

func newUI(brand string) (*ui, error) {
	u := &ui{brand: brand}
	st, err := fs.Sub(assets, "assets/static")
	if err != nil {
		return nil, err
	}
	u.static = st
	if u.assetV, err = hashFS(st); err != nil {
		return nil, err
	}
	if err := u.parse(); err != nil {
		return nil, err
	}
	return u, nil
}

// cspFor は画面の CSP を返す。自分のオリジンのものだけを読み込む。
// form-action には 'self' のほか、その画面のフォームを送ったあとに転送されうるオリジン（formAction）だけを足す。
// 登録済みのクライアントを全部並べると、関係のない人に管理者ポータルなどのホスト名を見せてしまうため。
func cspFor(formAction []string) string {
	fa := []string{"'self'"}
	for _, o := range formAction {
		if o != "" && !slices.Contains(fa, o) {
			fa = append(fa, o)
		}
	}
	return strings.Join([]string{
		"default-src 'none'",
		"script-src 'self'",
		"style-src 'self'",
		"img-src 'self' data:",
		"font-src 'self'",
		"connect-src 'self'",
		"form-action " + strings.Join(fa, " "),
		"frame-ancestors 'none'",
		"base-uri 'none'",
	}, "; ")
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

func fmtDate(t time.Time) string     { return t.In(jst).Format("2006-01-02") }
func fmtDateTime(t time.Time) string { return t.In(jst).Format("2006-01-02 15:04") }

func (u *ui) funcs() template.FuncMap {
	return template.FuncMap{
		"asset":    func(name string) string { return "/static/" + name + "?v=" + u.assetV },
		"date":     fmtDate,
		"datetime": fmtDateTime,
		"dateptr": func(t *time.Time) string {
			if t == nil {
				return ""
			}
			return fmtDateTime(*t)
		},
	}
}

func (u *ui) parse() error {
	u.pages = map[string]*template.Template{}
	entries, err := fs.ReadDir(assets, "assets/templates")
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, "_") || !strings.HasSuffix(name, ".html") {
			continue
		}
		t, err := template.New(name).Funcs(u.funcs()).ParseFS(assets, "assets/templates/_*.html", "assets/templates/"+name)
		if err != nil {
			return fmt.Errorf("template %s: %w", name, err)
		}
		u.pages[strings.TrimSuffix(name, ".html")] = t
	}
	return nil
}

// staticHandler は埋め込んだ静的ファイルを返す。
func (u *ui) staticHandler() http.Handler {
	fsrv := http.StripPrefix("/static/", http.FileServerFS(u.static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("v") == u.assetV {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=300")
		}
		fsrv.ServeHTTP(w, r)
	})
}

// Flash は次の画面に一度だけ出す知らせ。
type Flash struct {
	Kind string // ok か error
	Code string
	Text string
}

var flashTexts = map[string]Flash{
	"profile_saved":    {Kind: "ok", Text: "表示名を保存しました。"},
	"password_changed": {Kind: "ok", Text: "パスワードを変更しました。ほかの端末ではログアウトしました。"},
	"passkey_added":    {Kind: "ok", Text: "パスキーを追加しました。次からはこのパスキーでログインできます。"},
	"passkey_renamed":  {Kind: "ok", Text: "パスキーの名前を変更しました。"},
	"passkey_removed":  {Kind: "ok", Text: "パスキーを削除しました。"},
	"passkey_missing":  {Kind: "error", Text: "そのパスキーは見つかりませんでした。すでに削除されている可能性があります。"},
}

// Form は入力値とエラー。
type Form struct {
	Values  map[string]string
	Errors  map[string]string
	Message string
	Code    string
	Hint    string
}

// NewForm は空のフォームを作る。
func NewForm() *Form { return &Form{Values: map[string]string{}, Errors: map[string]string{}} }

func (f *Form) Get(k string) string { return f.Values[k] }
func (f *Form) Err(k string) string { return f.Errors[k] }

// Client は画面に出す利用側のサービス。
type Client struct {
	Name string
	Host string
}

// Page はすべての画面に渡す値。
type Page struct {
	Title  string
	Brand  string
	Viewer *store.User
	CSRF   string
	Flash  *Flash
	Nav    string
	Client *Client
	// Homes はログイン中の人に出す、サービスの入口へのリンク
	Homes []Link
	Form  *Form
	Data  any
	// formAction は CSP の form-action に足すオリジン（'self' のほか）。認可要求やログアウトの戻り先など、
	// この画面のフォームを送ったあとに転送される先のオリジンだけを入れる
	formAction []string
}

// render は画面 name を描画して書き出す。テンプレートの実行を span（template.render）にする
// （属性は画面の名前だけ。name はコードに書いた固定の名前）。
func (u *ui) render(ctx context.Context, w http.ResponseWriter, status int, name string, p *Page) error {
	t, ok := u.pages[name]
	if !ok {
		return fmt.Errorf("template %s が見つかりません", name)
	}
	p.Brand = u.brand
	if p.Form == nil {
		p.Form = NewForm()
	}
	var buf bytes.Buffer
	_, span := telemetry.StartSpan(ctx, "template.render", attribute.String("template.name", name))
	err := t.ExecuteTemplate(&buf, "layout", p)
	telemetry.End(span, err)
	if err != nil {
		return fmt.Errorf("template %s: %w", name, err)
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", cspFor(p.formAction))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
	return nil
}
