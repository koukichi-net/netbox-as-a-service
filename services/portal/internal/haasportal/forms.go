package haasportal

import (
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasid"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

// idProblem は headscale_id の規則違反を理由の文字列で返す（問題なければ空）。
func idProblem(id string) string {
	if id == "" {
		return "empty"
	}
	return haasid.Check(id)
}

// idMessage は空き確認の理由を画面の文に変える（NaaS の NetboxIDMessage と同じ言い回し）。
func idMessage(reason string) string {
	switch reason {
	case "empty":
		return "Headscale ID を入力してください"
	case haasid.ReasonInvalidFormat:
		return "小文字の英数字とハイフンで 3〜30 文字にしてください。先頭と末尾は英数字で、ハイフンは続けられません"
	case haasid.ReasonReserved:
		return "この名前はサービスで使うため予約されています。別の名前にしてください"
	case haasid.ReasonTaken:
		return "この Headscale ID はすでに使われています"
	}
	return ""
}

func isJapanese(msg string) bool {
	for _, r := range msg {
		if unicode.In(r, unicode.Hiragana, unicode.Katakana, unicode.Han) {
			return true
		}
	}
	return false
}

// fieldMsg は項目ごとのエラーを日本語にする。相手の文面が日本語ならそのまま使う。
func fieldMsg(msg, fallback string) string {
	if isJapanese(msg) {
		return msg
	}
	return fallback
}

// applyCreateError は申請の haas-tenant のエラーをフォームに写す。
func applyCreateError(f *web.Form, err error) {
	var ae *api.Error
	_ = errors.As(err, &ae)
	switch code := api.CodeOf(err); code {
	case "headscale_id_taken":
		f.Fail("headscale_id", idMessage(haasid.ReasonTaken))
	case "quota_exceeded":
		f.Message, f.Code = "持てる Headscale の数が上限に達しています。使っていないものを削除してから申請してください", code
	case "validation_failed":
		if ae == nil || len(ae.Fields) == 0 {
			f.Message, f.Code = "入力内容を確認してください", code
			return
		}
		for k, m := range ae.Fields {
			switch {
			case k == "headscale_id":
				f.Fail(k, fieldMsg(m, idMessage(haasid.ReasonInvalidFormat)))
			case k == "note":
				f.Fail(k, fieldMsg(m, "運営への連絡を確認してください"))
			case k == "owner_email" || k == "owner_name":
				f.Fail(k, fieldMsg(m, "アカウントの登録内容では申請できませんでした")+"（アカウントの画面で確かめてください）")
			case strings.HasPrefix(k, "settings"):
				// 取り込んだ設定の誤り。どの項目かを添えて、設定ファイルの欄に出す。
				f.Fail("config_yaml", settingLabel(strings.TrimPrefix(strings.TrimPrefix(k, "settings"), "."))+"："+fieldMsg(m, "値を確認してください"))
			default:
				f.Fail(k, fieldMsg(m, "入力内容を確認してください"))
			}
		}
	default:
		f.Message, f.Code = web.Message(code), code
	}
}

// applyImportError は設定ファイルの取り込みのエラーを config_yaml の欄に写す。写せたら true。
func applyImportError(f *web.Form, err error) bool {
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Status != 422 && ae.Status != 400 && ae.Status != 413 {
		return false
	}
	if ae.Status == 413 {
		f.Fail("config_yaml", "設定ファイルが大きすぎます")
		return true
	}
	if len(ae.Fields) == 0 {
		f.Fail("config_yaml", "設定ファイルを読めませんでした。YAML の書式を確かめてください")
		return true
	}
	// fields のキーは config_yaml、config_yaml.<キー>、settings.<項目>。どのキーの誤りかを添えて、まとめて出す
	keys := make([]string, 0, len(ae.Fields))
	for k := range ae.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		m := fieldMsg(ae.Fields[k], "値を確かめてください")
		switch {
		case k == "config_yaml":
			parts = append(parts, fieldMsg(ae.Fields[k], "設定ファイルを読めませんでした。YAML の書式を確かめてください"))
		case strings.HasPrefix(k, "config_yaml."):
			parts = append(parts, strings.TrimPrefix(k, "config_yaml.")+"："+m)
		default:
			parts = append(parts, settingLabel(strings.TrimPrefix(k, "settings."))+"："+m)
		}
	}
	f.Fail("config_yaml", strings.Join(parts, " / "))
	return true
}

// normalizeImported は取り込んだ settings を、比べたり送ったりする形にそろえる。
// ベースドメインが空なら既定値（<headscale_id>.tailnet.internal。ID が分からなければ空のまま）にする。
func normalizeImported(d haasapi.Doc, headscaleID string) haasapi.Doc {
	if d == nil {
		d = haasapi.Doc{}
	}
	dns, _ := d["dns"].(map[string]any)
	if dns == nil {
		return d
	}
	if bd, _ := dns["base_domain"].(string); bd == "" && headscaleID != "" {
		dns["base_domain"] = headscaleID + ".tailnet.internal"
	}
	return d
}

// settingChange は設定の違いの 1 行（画面用）。
type settingChange struct {
	Path, Label   string
	Before, After string
}

// ignoredKey は取り込まなかったキー（画面用）。
type ignoredKey struct {
	Key, Reason, Label string
}

// HasSecret は、取り込まなかったキーにシークレットがあるか（OIDC のタブで入力し直す案内を出す）。
func (p *importPreview) HasSecret() bool {
	for _, ig := range p.Ignored {
		if ig.Reason == haasapi.ReasonSecret {
			return true
		}
	}
	return false
}

// previewOf は before と after の違い、取り込まなかったキーを画面の形にする。
func previewOf(before, after haasapi.Doc, ignored []haasapi.Ignored) *importPreview {
	p := &importPreview{}
	for _, c := range haasapi.Diff(before, after) {
		p.Changes = append(p.Changes, settingChange{Path: c.Path, Label: settingLabel(c.Path), Before: c.Before, After: c.After})
	}
	for _, ig := range ignored {
		p.Ignored = append(p.Ignored, ignoredKey{Key: ig.Key, Reason: ig.Reason, Label: ignoredReason(ig.Reason)})
	}
	sort.SliceStable(p.Ignored, func(i, j int) bool { return reasonOrder(p.Ignored[i].Reason) < reasonOrder(p.Ignored[j].Reason) })
	p.Same = len(p.Changes) == 0
	return p
}

func reasonOrder(r string) int {
	switch r {
	case haasapi.ReasonUnsupported:
		return 0
	case haasapi.ReasonFixed:
		return 1
	case haasapi.ReasonSecret:
		return 2
	case haasapi.ReasonUnknown:
		return 3
	}
	return 4
}

// ignoredReason は取り込まなかった理由を画面の言葉にする（知らないコードはそのまま出す）。
func ignoredReason(code string) string {
	switch code {
	case haasapi.ReasonFixed:
		return "運営が固定している値です"
	case haasapi.ReasonUnsupported:
		return "このサービスでは使えません"
	case haasapi.ReasonUnknown:
		return "Headscale の設定にないキーです"
	case haasapi.ReasonSecret:
		return "シークレットは取り込みません。OIDC は無効の状態で取り込みます"
	}
	return code
}

// settingLabels は settings の項目の名前（Diff の Path）。無いものは Path をそのまま出す。
var settingLabels = map[string]string{
	"dns.magic_dns":                     "MagicDNS",
	"dns.base_domain":                   "ベースドメイン",
	"dns.override_local_dns":            "端末の DNS 設定を上書きする",
	"dns.nameservers.global":            "ネームサーバー",
	"dns.nameservers.split":             "分割 DNS",
	"dns.search_domains":                "検索ドメイン",
	"dns.extra_records":                 "追加のレコード",
	"oidc.enabled":                      "OIDC でのログイン",
	"oidc.issuer":                       "OIDC の発行元",
	"oidc.client_id":                    "OIDC のクライアント ID",
	"oidc.client_secret":                "OIDC のクライアントシークレット",
	"oidc.scope":                        "OIDC のスコープ",
	"oidc.allowed_domains":              "許可するメールのドメイン",
	"oidc.allowed_users":                "許可するユーザー",
	"oidc.allowed_groups":               "許可するグループ",
	"oidc.pkce.enabled":                 "PKCE",
	"oidc.pkce.method":                  "PKCE の方式",
	"oidc.email_verified_required":      "確認済みのメールアドレスだけを許可する",
	"oidc.use_expiry_from_token":        "ID トークンの期限を端末の期限にする",
	"oidc.extra_params":                 "認可要求に足すパラメーター",
	"node.expiry":                       "端末の期限",
	"node.ephemeral_inactivity_timeout": "一時的な端末を消すまでの時間",
	"prefixes.allocation":               "アドレスの割り当て方",
	"taildrop.enabled":                  "Taildrop",
}

// settingLabel は settings の項目（"dns.base_domain"、"dns.nameservers.global[0]" など）の名前を返す。
// 分割 DNS（dns.nameservers.split.<ドメイン>）のように、名前の後ろに続きがあるものは、いちばん長く合う名前を使う。
func settingLabel(path string) string {
	base := path
	if i := strings.IndexByte(base, '['); i >= 0 {
		base = base[:i]
	}
	for p := base; p != ""; {
		if l, ok := settingLabels[p]; ok {
			return l
		}
		i := strings.LastIndexByte(p, '.')
		if i < 0 {
			break
		}
		p = p[:i]
	}
	return path
}

// applyControlError は haas-control のエラーをフォームに写す。写せたら true（not_running と 404 と forbidden は写さず、呼び出し元が扱う）。
func applyControlError(f *web.Form, err error) bool {
	var ae *api.Error
	_ = errors.As(err, &ae)
	switch code := api.CodeOf(err); code {
	case haasapi.CodeUpstreamRejected:
		f.Message, f.Code = "Headscale がこの操作を受け付けませんでした。内容を確かめてください", code
		if ae != nil && ae.Message != "" {
			f.Details = append(f.Details, "Headscale の応答："+ae.Message)
		}
	case haasapi.CodeUpstreamUnavailable, haasapi.CodeTenantUnavailable, api.CodeUnavailable:
		f.Message, f.Code = unavailableText(err), haasapi.CodeUpstreamUnavailable
	case haasapi.CodeOperatorKeyRejected:
		f.Message, f.Code = "運営用の接続が無効になっているため、操作できませんでした。下の「接続を直す」で直してください", code
	case haasapi.CodeTooManyRequests:
		f.Message, f.Code = "操作が続いたか混み合っているため、いまは受け付けられません。"+waitText(err)+"もう一度お試しください", code
	case "validation_failed":
		if ae == nil || len(ae.Fields) == 0 {
			f.Message, f.Code = "入力内容を確認してください", code
			return true
		}
		for k, m := range ae.Fields {
			f.Fail(k, fieldMsg(m, "入力内容を確認してください"))
		}
	case "too_large":
		f.Message, f.Code = "送った内容が大きすぎるため、受け付けられませんでした", code
	default:
		return false
	}
	return true
}

// secretLineRe は設定ファイルの、シークレットを書く行（client_secret: <値>）。
var secretLineRe = regexp.MustCompile(`(?m)^(\s*(?:-\s+)?client_secret\s*:[ \t]*)(\S[^\r\n]*)$`)

// maskConfigSecrets は設定ファイルのシークレットの値を伏せる。シークレットは取り込まないので、haas-tenant に送る前と、
// 画面（入力欄と保存のフォームの hidden）に戻す前に伏せておく。
func maskConfigSecrets(yaml string) string {
	return secretLineRe.ReplaceAllStringFunc(yaml, func(line string) string {
		m := secretLineRe.FindStringSubmatch(line)
		if v := strings.Trim(strings.TrimSpace(m[2]), `"'`); v == "" || v == "********" {
			return line
		}
		return m[1] + `"********"`
	})
}

// waitText は、待つ時間の案内（Retry-After があれば「あと 30 秒ほど待ってから、」。60 秒以上は分か時間。web.WaitDuration）。
func waitText(err error) string {
	if d := web.WaitDuration(api.RetryAfterOf(err)); d != "" {
		return "あと " + d + "ほど待ってから、"
	}
	return "少し待ってから、"
}

// upstreamReason は、haas-control が Headscale に届かない理由を日本語で返したとき（応答が大きすぎるなど）、その文を返す。
func upstreamReason(err error) string {
	var ae *api.Error
	if errors.As(err, &ae) && ae.Code == haasapi.CodeUpstreamUnavailable && isJapanese(ae.Message) {
		return ae.Message
	}
	return ""
}

// unavailableText は Headscale に届かなかったときの文。
func unavailableText(err error) string {
	if m := upstreamReason(err); m != "" {
		return m
	}
	return "Headscale に接続できませんでした。しばらくしてから、もう一度お試しください"
}

// flashTooMany は、設定の変更か作り直しを続けて断られたときのお知らせ（Retry-After があれば秒数を添える。画面では分・時間に直す）。
func flashTooMany(s *web.Server, w http.ResponseWriter, err error) {
	if n := api.RetryAfterOf(err); n > 0 {
		s.SetFlash(w, "hs_too_many_wait", strconv.Itoa(n))
		return
	}
	s.SetFlash(w, "hs_too_many", "")
}
