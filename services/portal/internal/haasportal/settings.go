package haasportal

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

func (a *App) now() time.Time { return a.CurrentTime() }

// --- ACL ---

// samplePolicy はまだポリシーが無いときに入力欄に入れておく例（いまと同じく、すべての端末どうしを許可する）。
const samplePolicy = `{
  // 例：すべての端末どうしの通信を許可する（いまと同じ動き）
  "acls": [
    {"action": "accept", "src": ["*"], "dst": ["*:*"]}
  ]
}
`

func (a *App) acl(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	a.renderACL(w, r, http.StatusOK, inst, nil, false)
}

func (a *App) renderACL(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form, checked bool) {
	pol, err := a.Control.Policy(r.Context(), inst.ID, actor(r))
	if err != nil {
		a.loadFailed(w, r, inst, "acl", "tab_acl", err)
		return
	}
	empty := !pol.Stored || strings.TrimSpace(pol.Policy) == ""
	if f == nil {
		f = web.NewForm(nil)
		if empty {
			f.Values.Set("policy", samplePolicy)
		} else {
			f.Values.Set("policy", pol.Policy)
		}
	}
	f.Show("policy")
	a.renderTab(w, r, status, inst, "acl", "tab_acl", map[string]any{
		"Empty": empty, "UpdatedAt": fmtTime(pol.UpdatedAt), "Checked": checked,
	}, f)
}

func (a *App) saveACL(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = "acl"
	policy := strings.ReplaceAll(f.Get("policy"), "\r\n", "\n")
	f.Values.Set("policy", policy)
	switch {
	case strings.TrimSpace(policy) == "":
		f.Fail("policy", "ポリシーを入力してください。空のポリシーは保存できません")
	case len(policy) > haasapi.MaxPolicyBytes:
		f.Fail("policy", "ポリシーは 512KiB までにしてください")
	}
	check := f.Get("action") == "check"
	if f.OK() {
		var err error
		if check {
			err = a.Control.CheckPolicy(r.Context(), inst.ID, actor(r), policy)
		} else {
			err = a.Control.PutPolicy(r.Context(), inst.ID, actor(r), policy)
		}
		switch {
		case err == nil && check:
			a.renderACL(w, r, http.StatusOK, inst, f, true)
			return
		case err == nil:
			a.SetFlash(w, "hs_acl_saved", "")
			web.Redirect(w, r, back(inst, "/acl"))
			return
		}
		if a.postError(w, r, inst, f, err) {
			return
		}
		if f.Code == haasapi.CodeUpstreamRejected {
			f.Message = "ポリシーに誤りがあります。Headscale の指摘を見て直してください"
			if !check {
				f.Message += "（保存していません）"
			}
		}
	}
	a.renderACL(w, r, formStatus(f), inst, f, false)
}

// --- 設定（DNS と OIDC）の共通 ---

// settingsField は settings の項目の名前（haas-tenant の fields のキー）を、フォームの項目の名前にする。
func settingsField(path string, table map[string]string) (string, bool) {
	p := strings.TrimPrefix(path, "settings.")
	if i := strings.IndexByte(p, '['); i >= 0 {
		p = p[:i]
	}
	for prefix, name := range table {
		if p == prefix || strings.HasPrefix(p, prefix+".") {
			return name, true
		}
	}
	return "", false
}

// applySettingsError は PUT settings のエラーをフォームに写す。写せたら true（invalid_state などは呼び出し元が扱う）。
func applySettingsError(f *web.Form, err error, table map[string]string) bool {
	var ae *api.Error
	_ = errors.As(err, &ae)
	if api.CodeOf(err) != "validation_failed" {
		return false
	}
	if ae == nil || len(ae.Fields) == 0 {
		f.Message, f.Code = "入力内容を確認してください", "validation_failed"
		return true
	}
	for k, m := range ae.Fields {
		if table == nil {
			// 設定ファイルの取り込み：どの項目の誤りかを添えて、まとめて出す
			f.Message, f.Code = "取り込んだ設定に誤りがあります。設定ファイルを直してから、もう一度確かめてください", "validation_failed"
			f.Details = append(f.Details, settingLabel(strings.TrimPrefix(k, "settings."))+"："+fieldMsg(m, "値を確認してください"))
			continue
		}
		if name, ok := settingsField(k, table); ok {
			f.Fail(name, fieldMsg(m, "値を確認してください"))
			continue
		}
		f.Message, f.Code = "入力内容を確認してください", "validation_failed"
		f.Details = append(f.Details, settingLabel(strings.TrimPrefix(k, "settings."))+"："+fieldMsg(m, "値を確認してください"))
	}
	return true
}

// putSettings は settings を保存し、結果に応じてお知らせを出して移る。フォームに写したら false。
// 中身が今と同じなら、haas-tenant はジョブを積まない（再起動しない）ので、そのことを知らせる。
func (a *App) putSettings(w http.ResponseWriter, r *http.Request, inst *haasapi.Instance, f *web.Form, doc haasapi.Doc, table map[string]string) bool {
	after, err := a.Tenant.PutSettings(r.Context(), inst.ID, viewer(r).ID, api.RoleUser, doc)
	switch {
	case err == nil && !haasapi.Changed(after):
		a.SetFlash(w, "hs_settings_same", "")
		web.Redirect(w, r, r.URL.Path)
		return true
	case err == nil:
		a.SetFlash(w, "hs_settings_updated", "")
		web.Redirect(w, r, "/instances/"+inst.ID)
		return true
	case api.CodeOf(err) == "invalid_state":
		a.SetFlash(w, "invalid_state", "")
		web.Redirect(w, r, "/instances/"+inst.ID)
		return true
	case api.CodeOf(err) == haasapi.CodeTooManyRequests:
		f.Message, f.Code = "設定の変更か作り直しを受け付けたばかりです。"+waitText(err)+"もう一度お試しください", haasapi.CodeTooManyRequests
		return false
	case api.IsNotFound(err):
		a.RenderError(w, r, http.StatusNotFound)
		return true
	case applySettingsError(f, err, table):
		return false
	}
	a.UpstreamError(w, r, err)
	return true
}

// repair は、運営用の API キーが無効になったときに Headscale を作り直して接続を直す（haas-tenant の reconfigure。settings は変えない）。
func (a *App) repair(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	_, err := a.Tenant.Reconfigure(r.Context(), inst.ID, viewer(r).ID, api.RoleUser)
	switch {
	case err == nil:
		a.SetFlash(w, "hs_repair_requested", "")
	case api.CodeOf(err) == "invalid_state":
		a.SetFlash(w, "invalid_state", "")
	case api.CodeOf(err) == haasapi.CodeTooManyRequests:
		flashTooMany(a.Server, w, err)
	case api.IsNotFound(err):
		a.RenderError(w, r, http.StatusNotFound)
		return
	default:
		a.UpstreamError(w, r, err)
		return
	}
	web.Redirect(w, r, "/instances/"+inst.ID)
}

// loadSettings は今の settings を読む。読めなければ応答を書いて nil を返す。
func (a *App) loadSettings(w http.ResponseWriter, r *http.Request, inst *haasapi.Instance) haasapi.Doc {
	doc, err := a.Tenant.Settings(r.Context(), inst.ID, viewer(r).ID, api.RoleUser)
	if err != nil {
		a.UpstreamError(w, r, err)
		return nil
	}
	return doc
}

// --- DNS ---

var dnsFields = map[string]string{
	"dns.magic_dns": "magic_dns", "dns.base_domain": "base_domain", "dns.override_local_dns": "nameservers",
	"dns.nameservers.global": "nameservers", "dns.nameservers.split": "split", "dns.search_domains": "search_domains",
	"dns.extra_records": "extra_records",
}

var dnsNameRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validDomain(s string) bool { return len(s) <= 253 && dnsNameRe.MatchString(s) }

// dnsForm は今の DNS の設定をフォームの値にする（ネームサーバーなどは 1 行に 1 つ）。
func dnsForm(d haasapi.DNS) *web.Form {
	f := web.NewForm(nil)
	if d.MagicDNS {
		f.Values.Set("magic_dns", "on")
	}
	if d.OverrideLocalDNS {
		f.Values.Set("override_local_dns", "on")
	}
	f.Values.Set("base_domain", d.BaseDomain)
	f.Values.Set("nameservers", strings.Join(d.Nameservers.Global, "\n"))
	var split []string
	for _, dom := range sortedKeys(d.Nameservers.Split) {
		split = append(split, dom+" "+strings.Join(d.Nameservers.Split[dom], " "))
	}
	f.Values.Set("split", strings.Join(split, "\n"))
	f.Values.Set("search_domains", strings.Join(d.SearchDomains, "\n"))
	var recs []string
	for _, rr := range d.ExtraRecords {
		recs = append(recs, rr.Name+" "+rr.Type+" "+rr.Value)
	}
	f.Values.Set("extra_records", strings.Join(recs, "\n"))
	return f
}

func (a *App) dns(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	doc := a.loadSettings(w, r, inst)
	if doc == nil {
		return
	}
	saved := doc.Typed().DNS
	a.renderDNS(w, r, http.StatusOK, inst, dnsForm(saved), saved.BaseDomain)
}

// renderDNS は DNS のタブを出す。savedBase は保存済みのベースドメイン（入力例を作るのに使う。誤った入力からは作らない）。
func (a *App) renderDNS(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form, savedBase string) {
	f.Show("magic_dns", "base_domain", "nameservers", "split", "search_domains", "extra_records")
	defBase := inst.HeadscaleID + ".tailnet.internal"
	if savedBase == "" {
		savedBase = defBase
	}
	a.renderTab(w, r, status, inst, "dns", "tab_dns", map[string]any{"DefaultBase": defBase, "SavedBase": savedBase}, f)
}

// parseDNS はフォームの値を settings の dns の節にする。誤りは f に書く。
func parseDNS(f *web.Form) map[string]any {
	ns := parseNameservers(f)
	override := f.Has("override_local_dns", "on")
	if override && len(ns) == 0 {
		f.Fail("nameservers", "端末の DNS 設定を上書きするときは、ネームサーバーを 1 つ以上書いてください")
	}
	return map[string]any{
		"magic_dns": f.Has("magic_dns", "on"), "base_domain": parseBaseDomain(f), "override_local_dns": override,
		"nameservers":    map[string]any{"global": ns, "split": parseSplitDNS(f)},
		"search_domains": parseSearchDomains(f), "extra_records": parseExtraRecords(f),
	}
}

func parseBaseDomain(f *web.Form) string {
	base := strings.ToLower(strings.TrimSpace(f.Get("base_domain")))
	f.Values.Set("base_domain", base)
	switch {
	case base == "":
		f.Fail("base_domain", "ベースドメインを入力してください")
	case !validDomain(base) || !strings.Contains(base, "."):
		f.Fail("base_domain", "ドメイン名の形にしてください（例 office.tailnet.internal）")
	}
	return base
}

// parseNameservers は 1 行に 1 つのネームサーバー（IP アドレスか DoH の URL）。
func parseNameservers(f *web.Form) []any {
	out := []any{}
	for _, l := range splitLines(f.Get("nameservers")) {
		if _, err := netip.ParseAddr(l); err != nil && !strings.HasPrefix(l, "https://") {
			f.Fail("nameservers", "「"+l+"」は IP アドレスではありません。1 行に 1 つずつ書いてください")
		}
		out = append(out, l)
	}
	return out
}

// parseSplitDNS は 1 行に「ドメイン ネームサーバー…」。
func parseSplitDNS(f *web.Form) map[string]any {
	out := map[string]any{}
	for i, l := range splitLines(f.Get("split")) {
		parts := strings.Fields(l)
		if len(parts) < 2 {
			f.Fail("split", fmt.Sprintf("%d 行目：「ドメイン ネームサーバー」の形で書いてください", i+1))
			continue
		}
		if !validDomain(parts[0]) {
			f.Fail("split", fmt.Sprintf("%d 行目：「%s」はドメイン名ではありません", i+1, parts[0]))
		}
		addrs := []any{}
		for _, ad := range parts[1:] {
			if _, err := netip.ParseAddr(ad); err != nil {
				f.Fail("split", fmt.Sprintf("%d 行目：「%s」は IP アドレスではありません", i+1, ad))
			}
			addrs = append(addrs, ad)
		}
		out[parts[0]] = addrs
	}
	return out
}

func parseSearchDomains(f *web.Form) []any {
	out := []any{}
	for _, l := range splitLines(f.Get("search_domains")) {
		if !validDomain(l) {
			f.Fail("search_domains", "「"+l+"」はドメイン名ではありません。1 行に 1 つずつ書いてください")
		}
		out = append(out, l)
	}
	return out
}

// parseExtraRecords は 1 行に「名前 種類 値」（種類は A か AAAA）。
func parseExtraRecords(f *web.Form) []any {
	out := []any{}
	for i, l := range splitLines(f.Get("extra_records")) {
		parts := strings.Fields(l)
		if len(parts) != 3 {
			f.Fail("extra_records", fmt.Sprintf("%d 行目：「名前 種類 値」の形で書いてください（例 nas.example.internal A 100.64.0.5）", i+1))
			continue
		}
		name, typ := strings.ToLower(parts[0]), strings.ToUpper(parts[1])
		addr, err := netip.ParseAddr(parts[2])
		switch {
		case !validDomain(name):
			f.Fail("extra_records", fmt.Sprintf("%d 行目：「%s」は名前（ドメイン名）ではありません", i+1, parts[0]))
		case typ != "A" && typ != "AAAA":
			f.Fail("extra_records", fmt.Sprintf("%d 行目：種類は A か AAAA にしてください", i+1))
		case err != nil || (typ == "A") != addr.Is4():
			f.Fail("extra_records", fmt.Sprintf("%d 行目：値は %s の IP アドレスにしてください", i+1, map[string]string{"A": "IPv4", "AAAA": "IPv6"}[typ]))
		}
		out = append(out, map[string]any{"name": name, "type": typ, "value": parts[2]})
	}
	if len(out) > 500 {
		f.Fail("extra_records", "追加のレコードは 500 件までにしてください")
	}
	return out
}

func (a *App) saveDNS(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	doc := a.loadSettings(w, r, inst)
	if doc == nil {
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = "dns"
	section := parseDNS(f)
	if f.OK() {
		next, err := doc.With("dns", section)
		if err != nil {
			a.UpstreamError(w, r, err)
			return
		}
		if a.putSettings(w, r, inst, f, next, dnsFields) {
			return
		}
	}
	a.renderDNS(w, r, formStatus(f), inst, f, doc.Typed().DNS.BaseDomain)
}

// --- OIDC ---

var oidcFields = map[string]string{
	"oidc.enabled": "enabled", "oidc.issuer": "issuer", "oidc.client_id": "client_id", "oidc.client_secret": "client_secret",
	"oidc.scope": "scope", "oidc.allowed_domains": "allowed_domains", "oidc.allowed_users": "allowed_users",
	"oidc.allowed_groups": "allowed_groups", "oidc.pkce": "pkce_method", "oidc.extra_params": "extra_params",
	"oidc.email_verified_required": "email_verified_required", "oidc.use_expiry_from_token": "use_expiry_from_token",
}

func oidcForm(o haasapi.OIDC) *web.Form {
	f := web.NewForm(nil)
	for k, on := range map[string]bool{"enabled": o.Enabled, "pkce": o.PKCE.Enabled,
		"email_verified_required": o.EmailVerifiedRequired, "use_expiry_from_token": o.UseExpiryFromToken} {
		if on {
			f.Values.Set(k, "on")
		}
	}
	f.Values.Set("issuer", o.Issuer)
	f.Values.Set("client_id", o.ClientID)
	scope := o.Scope
	if len(scope) == 0 {
		scope = []string{"openid", "profile", "email"}
	}
	f.Values.Set("scope", strings.Join(scope, " "))
	f.Values.Set("allowed_domains", strings.Join(o.AllowedDomains, "\n"))
	f.Values.Set("allowed_users", strings.Join(o.AllowedUsers, "\n"))
	f.Values.Set("allowed_groups", strings.Join(o.AllowedGroups, "\n"))
	method := o.PKCE.Method
	if method == "" {
		method = "S256"
	}
	f.Values.Set("pkce_method", method)
	var params []string
	for _, k := range sortedKeys(o.ExtraParams) {
		params = append(params, k+"="+o.ExtraParams[k])
	}
	f.Values.Set("extra_params", strings.Join(params, "\n"))
	return f
}

func (a *App) oidc(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	doc := a.loadSettings(w, r, inst)
	if doc == nil {
		return
	}
	o := doc.Typed().OIDC
	a.renderOIDC(w, r, http.StatusOK, inst, oidcForm(o), o.ClientSecretSet)
}

func (a *App) renderOIDC(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form, secretSet bool) {
	// クライアントシークレットは画面に戻さない（送り直した画面でも空にする）
	f.Values.Del("client_secret")
	f.Show("enabled", "issuer", "client_id", "client_secret", "scope", "allowed_domains", "allowed_users",
		"allowed_groups", "pkce_method", "email_verified_required", "use_expiry_from_token", "extra_params")
	a.renderTab(w, r, status, inst, "oidc", "tab_oidc", map[string]any{
		"SecretSet": secretSet, "RedirectURI": inst.URL + "/oidc/callback",
	}, f)
}

// parseOIDC はフォームの値を settings の oidc の節にする。クライアントシークレットは入力したときだけ送る。
func parseOIDC(f *web.Form, secretSet bool) map[string]any {
	enabled := f.Has("enabled", "on")
	issuer := checkIssuer(f, enabled)
	clientID := strings.TrimSpace(f.Get("client_id"))
	secret := strings.TrimSpace(f.Get("client_secret"))
	f.Values.Set("client_id", clientID)
	if enabled && clientID == "" {
		f.Fail("client_id", "クライアント ID を入力してください")
	}
	if enabled && secret == "" && !secretSet {
		f.Fail("client_secret", "クライアントシークレットを入力してください")
	}
	method := f.Get("pkce_method")
	if method != "S256" && method != "plain" {
		f.Fail("pkce_method", "S256 か plain を選んでください")
	}
	out := map[string]any{
		"enabled": enabled, "issuer": issuer, "client_id": clientID, "scope": parseScope(f),
		"allowed_domains": wordList(f, "allowed_domains"), "allowed_users": wordList(f, "allowed_users"),
		"allowed_groups":          wordList(f, "allowed_groups"),
		"pkce":                    map[string]any{"enabled": f.Has("pkce", "on"), "method": method},
		"email_verified_required": f.Has("email_verified_required", "on"),
		"use_expiry_from_token":   f.Has("use_expiry_from_token", "on"),
		"extra_params":            parseExtraParams(f),
	}
	if secret != "" {
		out["client_secret"] = secret
	}
	return out
}

// checkIssuer は発行元の URL を確かめる（有効にするとき、または入力があるときだけ）。
func checkIssuer(f *web.Form, enabled bool) string {
	issuer := strings.TrimSpace(f.Get("issuer"))
	f.Values.Set("issuer", issuer)
	if issuer == "" && !enabled {
		return issuer
	}
	u, err := url.Parse(issuer)
	switch {
	case issuer == "":
		f.Fail("issuer", "発行元の URL を入力してください")
	case err != nil || u.Scheme != "https" || u.Host == "":
		f.Fail("issuer", "https:// で始まる URL にしてください")
	case u.User != nil || u.Fragment != "" || strings.Contains(issuer, "#"):
		f.Fail("issuer", "ユーザー情報や # を含めないでください")
	}
	return issuer
}

// parseScope は空白で区切ったスコープ（空なら既定の openid profile email）。openid が要る。
func parseScope(f *web.Form) []any {
	scope := splitWords(f.Get("scope"))
	if len(scope) == 0 {
		scope = []string{"openid", "profile", "email"}
	}
	out := make([]any, 0, len(scope))
	hasOpenID := false
	for _, s := range scope {
		hasOpenID = hasOpenID || s == "openid"
		out = append(out, s)
	}
	if !hasOpenID {
		f.Fail("scope", "スコープに openid を含めてください")
	}
	return out
}

// parseExtraParams は 1 行に「名前=値」。
func parseExtraParams(f *web.Form) map[string]any {
	out := map[string]any{}
	for i, l := range splitLines(f.Get("extra_params")) {
		k, v, ok := strings.Cut(l, "=")
		if !ok || strings.TrimSpace(k) == "" {
			f.Fail("extra_params", fmt.Sprintf("%d 行目：「名前=値」の形で書いてください", i+1))
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

func wordList(f *web.Form, name string) []any {
	out := []any{}
	for _, x := range splitWords(f.Get(name)) {
		out = append(out, x)
	}
	return out
}

func (a *App) saveOIDC(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	doc := a.loadSettings(w, r, inst)
	if doc == nil {
		return
	}
	secretSet := doc.Typed().OIDC.ClientSecretSet
	f := web.NewForm(r.PostForm)
	f.Name = "oidc"
	section := parseOIDC(f, secretSet)
	if f.OK() {
		next, err := doc.With("oidc", section)
		if err != nil {
			a.UpstreamError(w, r, err)
			return
		}
		if a.putSettings(w, r, inst, f, next, oidcFields) {
			return
		}
	}
	a.renderOIDC(w, r, formStatus(f), inst, f, secretSet)
}

// --- 設定ファイル ---

func (a *App) config(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	a.renderConfig(w, r, http.StatusOK, inst, nil, nil)
}

func (a *App) renderConfig(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form, preview *importPreview) {
	data := map[string]any{"Preview": preview}
	if yaml, err := a.Tenant.ExportConfig(r.Context(), inst.ID, viewer(r).ID, api.RoleUser); err != nil {
		a.Logger.Warn("export config", "err", err)
		data["ExportFailed"] = true
	} else {
		data["Export"] = string(yaml)
	}
	if f == nil {
		f = web.NewForm(nil)
	}
	f.Show("config_yaml")
	a.renderTab(w, r, status, inst, "config", "tab_config", data, f)
}

// configDownload は書き出した config.yaml をファイルとして返す。
func (a *App) configDownload(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	yaml, err := a.Tenant.ExportConfig(r.Context(), inst.ID, viewer(r).ID, api.RoleUser)
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+inst.HeadscaleID+`-config.yaml"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(yaml)
}

// importFor は貼り付けた設定ファイルを取り込み、今の設定との違いを返す。誤りは f に書く。
// クライアントシークレットは取り込まないので、送る前と画面に戻す前に、その値を伏せる（maskConfigSecrets）。
func (a *App) importFor(w http.ResponseWriter, r *http.Request, inst *haasapi.Instance, f *web.Form) (haasapi.Doc, *importPreview, bool) {
	yaml := maskConfigSecrets(f.Get("config_yaml"))
	f.Values.Set("config_yaml", yaml)
	if strings.TrimSpace(yaml) == "" {
		f.Fail("config_yaml", "取り込む設定ファイルを貼り付けてください")
		return nil, nil, true
	}
	res, err := a.Tenant.ImportConfig(r.Context(), yaml, inst.HeadscaleID)
	if err != nil {
		if !applyImportError(f, err) {
			a.UpstreamError(w, r, err)
			return nil, nil, false
		}
		return nil, nil, true
	}
	cur := a.loadSettings(w, r, inst)
	if cur == nil {
		return nil, nil, false
	}
	next := normalizeImported(res.Settings, inst.HeadscaleID)
	// 取り込んだ settings に client_secret は入らない（OIDC は無効の状態で返る）。PUT で client_secret を省くので、
	// haas-tenant は今のシークレットを残す。OIDC を使うには、保存したあと OIDC のタブで有効にし直してもらう。
	return next, previewOf(cur, next, res.Ignored), true
}

func (a *App) previewConfig(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = "import"
	_, preview, ok := a.importFor(w, r, inst, f)
	if !ok {
		return
	}
	status := http.StatusOK
	if !f.OK() {
		status = http.StatusUnprocessableEntity
	}
	a.renderConfig(w, r, status, inst, f, preview)
}

func (a *App) saveConfig(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = "import"
	next, preview, ok := a.importFor(w, r, inst, f)
	if !ok {
		return
	}
	if f.OK() {
		if a.putSettings(w, r, inst, f, next, nil) {
			return
		}
	}
	a.renderConfig(w, r, formStatus(f), inst, f, preview)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
