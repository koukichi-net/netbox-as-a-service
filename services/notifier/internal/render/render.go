// Package render はテンプレートの data を検査し、件名と本文（text / HTML）を描画する。
package render

import (
	"bytes"
	"encoding/json"
	"fmt"
	htemplate "html/template"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	ttemplate "text/template"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/validate"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/templates"
)

type Kind int

const (
	Line      Kind = iota // 1 行の文字列（件名にも入りうるので改行を許さない）
	Multiline             // 改行を含められる文字列
	URL                   // http か https の絶対 URL（ホストは ALLOWED_URL_HOSTS に合うものだけ）
	Email                 // メールアドレス（表示用）
	Enum                  // Values のどれか
	Int                   // 整数（JSON の数か数字だけの文字列。MinInt〜MaxInt）。保存と描画は 10 進の文字列
)

type Field struct {
	Name       string
	Kind       Kind
	AllowEmpty bool
	// Optional なら省略できる。省略されたときは Default（空文字もありうる）を入れる
	Optional bool
	Default  string
	Values   []string // Enum のときに許す値
	Max      int      // 文字数の上限（0 なら種類ごとの既定）
	MinInt   int      // Int のときの下限
	MaxInt   int      // Int のときの上限
}

// days は日数の項目（有効期限の案内に使う）。
func days(name string, optional bool, min int) Field {
	return Field{Name: name, Kind: Int, Optional: optional, MinInt: min, MaxInt: 3650}
}

// DefaultBrand は brand_name が省略されたときに本文と外枠に出すサービス名（NaaS と auth のテンプレート）。
const DefaultBrand = "NetBox as a Service"

// HaaSBrand は HaaS のテンプレート（haas_*）の外枠に出すサービス名。
const HaaSBrand = "Headscale as a Service"

// Product はテンプレートがどの製品のものか。外枠のサービス名と差出人を製品ごとに選ぶ。
type Product string

const (
	ProductNaaS Product = "naas" // NaaS と auth のテンプレート（差出人は MAIL_FROM）
	ProductHaaS Product = "haas" // Headscale as a Service（haas_ で始まるテンプレート。差出人は HAAS_MAIL_FROM）
)

// HaaSPrefix は HaaS のテンプレート名の接頭辞。
const HaaSPrefix = "haas_"

// ProductOf はテンプレートの製品を返す。haas_ で始まるものが HaaS、ほかは NaaS。
func ProductOf(template string) Product {
	if strings.HasPrefix(template, HaaSPrefix) {
		return ProductHaaS
	}
	return ProductNaaS
}

// BrandOf は、brand_name が無いときに外枠に出すサービス名を返す。
func BrandOf(template string) string {
	if ProductOf(template) == ProductHaaS {
		return HaaSBrand
	}
	return DefaultBrand
}

// brand は auth が依頼するメールの任意の項目。本文と外枠に出すサービス名。
var brand = Field{Name: "brand_name", Optional: true, Default: DefaultBrand, Max: 100}

// Specs はテンプレートごとの data の項目。設計書 7 章の表と docs/haas-design.md 5.3 と同じ。
var Specs = map[string][]Field{
	"verify_email":   {{Name: "name"}, {Name: "verify_url", Kind: URL}, brand},
	"password_reset": {{Name: "name"}, {Name: "reset_url", Kind: URL}, brand},
	// 登録済みのアドレスで登録しようとした人への案内（auth が送る。登録の有無を画面に出さないため）
	"account_exists": {{Name: "login_url", Kind: URL}, {Name: "reset_url", Kind: URL}, brand},
	"passkey_changed": {
		{Name: "name"}, {Name: "action", Kind: Enum, Values: []string{"added", "removed"}},
		{Name: "passkey_name", Max: 100}, {Name: "account_url", Kind: URL, Optional: true}, brand,
	},
	"request_received":  {{Name: "name"}, {Name: "netbox_id"}, {Name: "fqdn"}},
	"admin_new_request": {{Name: "netbox_id"}, {Name: "requester_email", Kind: Email}, {Name: "admin_url", Kind: URL}},
	"request_rejected":  {{Name: "name"}, {Name: "netbox_id"}, {Name: "reason", Kind: Multiline, AllowEmpty: true}},
	"instance_ready": {
		{Name: "name"}, {Name: "netbox_id"}, {Name: "url", Kind: URL},
		{Name: "admin_username"}, {Name: "admin_password"},
		// 有効期限の案内。3 つともあるときだけ本文に出す
		days("ttl_days", true, 1), days("extend_days", true, 1), days("extend_window_days", true, 1),
	},
	"instance_deleted": {{Name: "name"}, {Name: "netbox_id"}},
	"instance_expiring": {
		{Name: "name"}, {Name: "netbox_id"}, {Name: "url", Kind: URL},
		{Name: "expires_at", Max: 100}, days("days_left", false, 0), {Name: "portal_url", Kind: URL},
		{Name: "extend_days", Kind: Int, Optional: true, Default: "30", MinInt: 1, MaxInt: 3650},
	},
	"instance_extended": {{Name: "name"}, {Name: "netbox_id"}, {Name: "expires_at", Max: 100}},
	"instance_expired":  {{Name: "name"}, {Name: "netbox_id"}},

	// HaaS（docs/haas-design.md 5.3）。NaaS の同名のものの netbox_id を headscale_id にし、admin_username と admin_password を除く
	"haas_request_received":  {{Name: "name"}, {Name: "headscale_id"}, {Name: "fqdn"}},
	"haas_admin_new_request": {{Name: "headscale_id"}, {Name: "requester_email", Kind: Email}, {Name: "admin_url", Kind: URL}},
	"haas_request_rejected":  {{Name: "name"}, {Name: "headscale_id"}, {Name: "reason", Kind: Multiline, AllowEmpty: true}},
	"haas_instance_ready": {
		{Name: "name"}, {Name: "headscale_id"}, {Name: "url", Kind: URL},
		// 有効期限の案内。3 つともあるときだけ本文に出す
		days("ttl_days", true, 1), days("extend_days", true, 1), days("extend_window_days", true, 1),
	},
	"haas_instance_deleted": {{Name: "name"}, {Name: "headscale_id"}},
	"haas_instance_expiring": {
		{Name: "name"}, {Name: "headscale_id"}, {Name: "url", Kind: URL},
		{Name: "expires_at", Max: 100}, days("days_left", false, 0), {Name: "portal_url", Kind: URL},
		{Name: "extend_days", Kind: Int, Optional: true, Default: "30", MinInt: 1, MaxInt: 3650},
	},
	"haas_instance_extended": {{Name: "name"}, {Name: "headscale_id"}, {Name: "expires_at", Max: 100}},
	"haas_instance_expired":  {{Name: "name"}, {Name: "headscale_id"}},
}

const (
	maxLine      = 500
	maxMultiline = 4000
	maxURL       = 2000
)

// Names はテンプレート名を並べて返す。
func Names() []string {
	out := make([]string, 0, len(Specs))
	for k := range Specs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type Renderer struct {
	text map[string]*ttemplate.Template
	html map[string]*htemplate.Template
}

type Rendered struct {
	Subject string
	Text    string
	HTML    string
}

func New() (*Renderer, error) {
	r := &Renderer{text: map[string]*ttemplate.Template{}, html: map[string]*htemplate.Template{}}
	layout, err := htemplate.New("layout.html").Funcs(htemplate.FuncMap{"nl2br": nl2br}).
		Option("missingkey=error").ParseFS(templates.FS, "layout.html")
	if err != nil {
		return nil, fmt.Errorf("layout.html: %w", err)
	}
	for name := range Specs {
		t, err := ttemplate.New(name+".txt").Option("missingkey=error").ParseFS(templates.FS, name+".txt")
		if err != nil {
			return nil, fmt.Errorf("%s.txt: %w", name, err)
		}
		if t.Lookup("subject") == nil {
			return nil, fmt.Errorf("%s.txt: subject の define がありません", name)
		}
		r.text[name] = t

		h, err := layout.Clone()
		if err != nil {
			return nil, err
		}
		if _, err := h.ParseFS(templates.FS, name+".html"); err != nil {
			return nil, fmt.Errorf("%s.html: %w", name, err)
		}
		if h.Lookup("content") == nil {
			return nil, fmt.Errorf("%s.html: content の define がありません", name)
		}
		r.html[name] = h
	}
	return r, nil
}

// Validate は data を検査し、テンプレートに必要な項目だけを取り出して返す。
// 問題があれば fields（"data.name" などのキーと説明）を返す。URL 型の項目は urls で検査する（nil ならどれも通さない）。
func Validate(template string, data map[string]any, urls *validate.URLPolicy) (map[string]string, map[string]string) {
	spec, ok := Specs[template]
	if !ok {
		return nil, map[string]string{"template": "未知のテンプレートです"}
	}
	clean := make(map[string]string, len(spec))
	errs := map[string]string{}
	for _, f := range spec {
		key := "data." + f.Name
		raw, present := data[f.Name]
		if !present || raw == nil {
			if f.Optional {
				clean[f.Name] = f.Default
				continue
			}
			errs[key] = "必須です"
			continue
		}
		if f.Kind == Int {
			v, msg := checkInt(f, raw)
			if msg != "" {
				errs[key] = msg
				continue
			}
			clean[f.Name] = v
			continue
		}
		s, isStr := raw.(string)
		if !isStr {
			errs[key] = "文字列で指定してください"
			continue
		}
		if f.Kind == Multiline {
			s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
		}
		s = strings.TrimSpace(s)
		if s == "" {
			switch {
			case f.Optional:
				clean[f.Name] = f.Default
			case f.AllowEmpty:
				clean[f.Name] = ""
			default:
				errs[key] = "必須です"
			}
			continue
		}
		v, msg := checkValue(f, s, urls)
		if msg != "" {
			errs[key] = msg
			continue
		}
		clean[f.Name] = v
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return clean, nil
}

// checkValue は 1 項目を検査し、保存する値（メールアドレスは小文字にそろえる）と誤りの説明を返す。
func checkValue(f Field, s string, urls *validate.URLPolicy) (string, string) {
	if !utf8.ValidString(s) {
		return "", "UTF-8 ではありません"
	}
	limit := maxLine
	switch f.Kind {
	case Multiline:
		limit = maxMultiline
	case URL:
		limit = maxURL
	}
	if f.Max > 0 {
		limit = f.Max
	}
	if utf8.RuneCountInString(s) > limit {
		return "", fmt.Sprintf("%d 文字以内にしてください", limit)
	}
	for _, r := range s {
		if f.Kind == Multiline && (r == '\n' || r == '\t') {
			continue
		}
		// 改行や制御文字はヘッダーへの注入につながるので受け付けない
		if validate.UnsafeRune(r) {
			return "", "改行や制御文字を含められません"
		}
	}
	switch f.Kind {
	case URL:
		if msg := urls.Check(s); msg != "" {
			return "", msg
		}
	case Email:
		v, msg := validate.Recipient(s)
		if msg != "" {
			return "", msg
		}
		return v, ""
	case Enum:
		if !slices.Contains(f.Values, s) {
			return "", strings.Join(f.Values, " か ") + " を指定してください"
		}
	}
	return s, ""
}

// checkInt は整数の項目を検査し、10 進の文字列にして返す。JSON の数（float64 か json.Number）と、数字だけの文字列を受け付ける。
func checkInt(f Field, raw any) (string, string) {
	var n int64
	switch v := raw.(type) {
	case float64:
		if v != math.Trunc(v) || math.Abs(v) > 1e15 {
			return "", "整数で指定してください"
		}
		n = int64(v)
	case int:
		n = int64(v)
	case int64:
		n = v
	case json.Number:
		i, err := v.Int64()
		if err != nil {
			return "", "整数で指定してください"
		}
		n = i
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return "", "整数で指定してください"
		}
		n = i
	default:
		return "", "整数で指定してください"
	}
	if n < int64(f.MinInt) || n > int64(f.MaxInt) {
		return "", fmt.Sprintf("%d〜%d の整数にしてください", f.MinInt, f.MaxInt)
	}
	return strconv.FormatInt(n, 10), ""
}

// Subject は件名だけを描画する（受付時に保存するため）。
func (r *Renderer) Subject(template string, data map[string]string) (string, error) {
	t, ok := r.text[template]
	if !ok {
		return "", fmt.Errorf("未知のテンプレート: %s", template)
	}
	var b bytes.Buffer
	if err := t.ExecuteTemplate(&b, "subject", data); err != nil {
		return "", err
	}
	s := strings.TrimSpace(b.String())
	if strings.ContainsAny(s, "\r\n") {
		return "", fmt.Errorf("件名に改行が入りました")
	}
	return s, nil
}

// Render は件名と本文を描画する。
func (r *Renderer) Render(template string, data map[string]string) (Rendered, error) {
	subject, err := r.Subject(template, data)
	if err != nil {
		return Rendered{}, err
	}
	var tb bytes.Buffer
	if err := r.text[template].Execute(&tb, data); err != nil {
		return Rendered{}, err
	}
	hd := make(map[string]string, len(data)+1)
	for k, v := range data {
		hd[k] = v
	}
	hd["subject"] = subject
	// 外枠に出すサービス名。既定は製品ごと（BrandOf）で、brand_name を受け付けるテンプレートだけが変えられる
	hd["brand"] = BrandOf(template)
	if b := data["brand_name"]; b != "" {
		hd["brand"] = b
	}
	var hb bytes.Buffer
	if err := r.html[template].Execute(&hb, hd); err != nil {
		return Rendered{}, err
	}
	return Rendered{
		Subject: subject,
		Text:    tidy(tb.String()),
		HTML:    tidy(hb.String()),
	}, nil
}

// tidy は先頭の空行を落とし、行末の空白を除き、最後を改行 1 つにそろえる。
func tidy(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	s = strings.Join(lines, "\n")
	s = strings.TrimLeft(s, "\n")
	return strings.TrimRight(s, "\n") + "\n"
}

func nl2br(s string) htemplate.HTML {
	parts := strings.Split(s, "\n")
	for i, p := range parts {
		parts[i] = htemplate.HTMLEscapeString(p)
	}
	return htemplate.HTML(strings.Join(parts, "<br>\n"))
}
