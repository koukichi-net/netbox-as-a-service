package fakeupstream

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// defaultHSettings は haas-design.md 4.1 の既定値。
func defaultHSettings(headscaleID string) map[string]any {
	return map[string]any{
		"dns": map[string]any{
			"magic_dns": true, "base_domain": headscaleID + ".tailnet.internal", "override_local_dns": false,
			"nameservers":    map[string]any{"global": []any{"1.1.1.1"}, "split": map[string]any{}},
			"search_domains": []any{}, "extra_records": []any{},
		},
		"oidc": map[string]any{
			"enabled": false, "issuer": "", "client_id": "",
			"scope":           []any{"openid", "profile", "email"},
			"allowed_domains": []any{}, "allowed_users": []any{}, "allowed_groups": []any{},
			"pkce":                    map[string]any{"enabled": true, "method": "S256"},
			"email_verified_required": true, "use_expiry_from_token": false, "extra_params": map[string]any{},
		},
		"node":     map[string]any{"expiry": "0", "ephemeral_inactivity_timeout": "30m"},
		"prefixes": map[string]any{"allocation": "sequential"},
		"taildrop": map[string]any{"enabled": true},
	}
}

func cloneJSON(v map[string]any) map[string]any {
	b, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

// publicSettings は読み出しの形（クライアントシークレットは client_secret_set だけ）。
func (in *HInstance) publicSettings() map[string]any {
	s := cloneJSON(in.Settings)
	if o, ok := s["oidc"].(map[string]any); ok {
		delete(o, "client_secret")
		o["client_secret_set"] = in.ClientSecret != ""
	}
	return s
}

var (
	domainRe   = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)
	durationRe = regexp.MustCompile(`^(0|([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+)$`)
)

// mergeSettings は既定値に送られた settings を重ね、haas-tenant と同じ考え方で検査する（細部は省いている）。
// 戻り値はクライアントシークレットを除いた settings、クライアントシークレット、項目ごとのエラー。
func mergeSettings(base, in map[string]any, baseDomain, headscaleID string) (map[string]any, string, map[string]string) {
	out := cloneJSON(base)
	for k, v := range in {
		if m, ok := v.(map[string]any); ok {
			sec, _ := out[k].(map[string]any)
			if sec == nil {
				sec = map[string]any{}
			}
			for kk, vv := range m {
				sec[kk] = vv
			}
			out[k] = sec
			continue
		}
		out[k] = v
	}
	fields := map[string]string{}
	secret := ""
	dns, _ := out["dns"].(map[string]any)
	bd, _ := dns["base_domain"].(string)
	if bd == "" {
		// 空は既定値（<headscale_id>.tailnet.internal）
		bd = headscaleID + ".tailnet.internal"
		dns["base_domain"] = bd
	}
	host := headscaleID + "." + baseDomain
	switch {
	case !domainRe.MatchString(bd):
		fields["dns.base_domain"] = "DNS の名前の形にしてください"
	case bd == host || strings.HasSuffix(host, "."+bd) || strings.HasSuffix(bd, "."+host):
		fields["dns.base_domain"] = "Headscale の URL のホスト名と同じ名前、その親や子のドメインにはできません"
	}
	ns, _ := dns["nameservers"].(map[string]any)
	global := strList(ns["global"])
	for i, a := range global {
		if _, err := netip.ParseAddr(a); err != nil && !strings.HasPrefix(a, "https://") {
			fields[fmt.Sprintf("dns.nameservers.global[%d]", i)] = "IP アドレスにしてください: " + a
		}
	}
	if ov, _ := dns["override_local_dns"].(bool); ov && len(global) == 0 {
		fields["dns.nameservers.global"] = "端末の DNS 設定を上書きするときは、ネームサーバーを 1 つ以上指定してください"
	}
	if split, ok := ns["split"].(map[string]any); ok {
		for d, v := range split {
			if !domainRe.MatchString(d) {
				fields["dns.nameservers.split"] = "ドメイン名にしてください: " + d
			}
			for _, a := range strList(v) {
				if _, err := netip.ParseAddr(a); err != nil {
					fields["dns.nameservers.split"] = "IP アドレスにしてください: " + a
				}
			}
		}
	}
	for i, d := range strList(dns["search_domains"]) {
		if !domainRe.MatchString(d) {
			fields[fmt.Sprintf("dns.search_domains[%d]", i)] = "ドメイン名にしてください: " + d
		}
	}
	if recs, ok := dns["extra_records"].([]any); ok {
		for i, r := range recs {
			m, _ := r.(map[string]any)
			typ, _ := m["type"].(string)
			val, _ := m["value"].(string)
			addr, err := netip.ParseAddr(val)
			if (typ != "A" && typ != "AAAA") || err != nil || (typ == "A") != addr.Is4() {
				fields[fmt.Sprintf("dns.extra_records[%d]", i)] = "種類は A か AAAA、値はその種類の IP アドレスにしてください"
			}
		}
	}
	oidc, _ := out["oidc"].(map[string]any)
	if s, ok := oidc["client_secret"].(string); ok {
		secret = s
		delete(oidc, "client_secret")
	}
	delete(oidc, "client_secret_set")
	if en, _ := oidc["enabled"].(bool); en {
		iss, _ := oidc["issuer"].(string)
		u, err := url.Parse(iss)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
			fields["oidc.issuer"] = "https:// で始まる URL にしてください"
		}
		if id, _ := oidc["client_id"].(string); strings.TrimSpace(id) == "" {
			fields["oidc.client_id"] = "クライアント ID を入力してください"
		}
	}
	if sc := strList(oidc["scope"]); len(sc) > 0 && !contains(sc, "openid") {
		fields["oidc.scope"] = "openid を含めてください"
	}
	if p, ok := oidc["pkce"].(map[string]any); ok {
		if m, _ := p["method"].(string); m != "S256" && m != "plain" {
			fields["oidc.pkce.method"] = "S256 か plain にしてください"
		}
	}
	node, _ := out["node"].(map[string]any)
	for _, k := range []string{"expiry", "ephemeral_inactivity_timeout"} {
		v, _ := node[k].(string)
		if !durationRe.MatchString(v) {
			fields["node."+k] = "Go の duration の形にしてください（例 30m、24h）"
		}
	}
	if v, _ := node["ephemeral_inactivity_timeout"].(string); durationRe.MatchString(v) {
		if d, err := time.ParseDuration(v); err == nil && d <= 65*time.Second {
			fields["node.ephemeral_inactivity_timeout"] = "65 秒より長くしてください"
		}
	}
	return out, secret, fields
}

func strList(v any) []string {
	xs, _ := v.([]any)
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// oidcSecretMissing は、OIDC を有効にするのにシークレットが無いか（haas-tenant の保存の検査と同じ）。
func oidcSecretMissing(settings map[string]any, secret string) bool {
	o, _ := settings["oidc"].(map[string]any)
	en, _ := o["enabled"].(bool)
	return en && secret == ""
}

// actorFor は操作者を確かめる（user なら持ち主だけ）。だめなら応答を書いて false。
func actorFor(w http.ResponseWriter, it *HInstance, in map[string]any) (string, string, bool) {
	actor, _ := in["actor_id"].(string)
	role, _ := in["actor_role"].(string)
	if actor == "" || (role != "user" && role != "admin") {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"actor_role": "actor_id と actor_role（user か admin）を指定してください"})
		return "", "", false
	}
	if role == "user" && actor != it.OwnerID {
		writeErr(w, 403, "forbidden", "自分のインスタンスだけを操作できます", nil)
		return "", "", false
	}
	return actor, role, true
}

// startReconfigure は updating にして作り直しを積み、履歴を残す。
func (h *HaaS) startReconfigure(it *HInstance, actor, role, event string) {
	now := time.Now().UTC()
	it.Status, it.UpdatedAt, it.LastRollbackAt = "updating", now, nil
	h.enqueue(it)
	if h.Advance > 0 {
		it.advanceAt = now.Add(h.Advance)
	}
	h.lastChange[it.ID] = time.Now()
	h.Events[it.ID] = append(h.Events[it.ID], Event{ID: h.nextID("E"), InstanceID: it.ID, ActorID: actor, ActorRole: role, Type: event,
		Detail: map[string]any{"from": "running", "to": "updating"}, CreatedAt: now})
}

func (h *HaaS) putSettings(w http.ResponseWriter, id string, in map[string]any) {
	it, ok := h.Instances[id]
	if !ok {
		writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
		return
	}
	actor, role, ok := actorFor(w, it, in)
	if !ok {
		return
	}
	if it.Status != "running" {
		writeErr(w, 409, "invalid_state", "状態 "+it.Status+" ではこの操作を行えません", nil)
		return
	}
	s, ok := in["settings"].(map[string]any)
	if !ok {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"settings": "必須です"})
		return
	}
	// 省いた項目は既定値（PUT は全体の置き換え）。クライアントシークレットは省けば今の値を残す。
	merged, secret, fields := mergeSettings(defaultHSettings(it.HeadscaleID), s, h.BaseDomain, it.HeadscaleID)
	if secret == "" {
		secret = it.ClientSecret
	}
	if oidcSecretMissing(merged, secret) {
		fields["oidc.client_secret"] = "OIDC を有効にするには、クライアントシークレットが必要です"
	}
	if len(fields) > 0 {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", prefixed(fields))
		return
	}
	// 中身が今と同じなら、ジョブを積まずに running のまま返す（haas-tenant と同じ）
	same, _ := json.Marshal(merged)
	cur, _ := json.Marshal(it.Settings)
	if string(same) == string(cur) && secret == it.ClientSecret {
		writeJSON(w, 200, map[string]any{"instance": it, "settings": it.publicSettings()})
		return
	}
	if h.rateLimited(w, it.ID) {
		return
	}
	it.Settings, it.ClientSecret = merged, secret
	h.startReconfigure(it, actor, role, "settings_changed")
	writeJSON(w, 200, map[string]any{"instance": it, "settings": it.publicSettings()})
}

// reconfigure は settings を変えずに作り直す（運営用の API キーも作り直されるので、operator_key_rejected が直る）。
func (h *HaaS) reconfigure(w http.ResponseWriter, id string, in map[string]any) {
	it, ok := h.Instances[id]
	if !ok {
		writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
		return
	}
	actor, role, ok := actorFor(w, it, in)
	if !ok {
		return
	}
	if it.Status != "running" {
		writeErr(w, 409, "invalid_state", "状態 "+it.Status+" ではこの操作を行えません", nil)
		return
	}
	if h.rateLimited(w, it.ID) {
		return
	}
	delete(h.OperatorKeyRejected, it.ID)
	h.startReconfigure(it, actor, role, "repair_requested")
	writeJSON(w, 200, map[string]any{"instance": it})
}

// prefixed は fields のキーに settings. を付ける（haas-tenant の検査の誤りの形）。
func prefixed(fields map[string]string) map[string]string {
	out := make(map[string]string, len(fields))
	for k, v := range fields {
		out["settings."+k] = v
	}
	return out
}

// importConfig は貼り付けた config.yaml の、settings に当たるキーだけを写す（保存はしない）。
func (h *HaaS) importConfig(w http.ResponseWriter, src, headscaleID string) {
	if strings.TrimSpace(src) == "" {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"config_yaml": "設定ファイルを貼り付けてください"})
		return
	}
	if n := strings.Count(src, "\n") + strings.Count(src, ","); n > 20000 {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"config_yaml": "要素が多すぎます（20,000 個まで）"})
		return
	}
	doc, err := parseYAML(src)
	if err != nil {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"config_yaml": "YAML として読めません: " + err.Error()})
		return
	}
	s := map[string]any{"dns": map[string]any{}, "oidc": map[string]any{}, "node": map[string]any{}, "prefixes": map[string]any{}, "taildrop": map[string]any{}}
	set := func(section, key string, v any) { s[section].(map[string]any)[key] = v }
	ignored := []map[string]string{}
	messages := map[string]string{"fixed": "運営が固定している値です", "unsupported": "このサービスでは使えません",
		"unknown": "Headscale の設定にないキーです", "secret": "シークレットは取り込みません"}
	ignore := func(key, reason string) {
		ignored = append(ignored, map[string]string{"key": key, "reason": reason, "message": messages[reason]})
	}
	fixedSections := map[string]bool{"noise": true, "database": true, "derp": true, "log": true, "logtail": true, "tls_letsencrypt_challenge_type": true}
	fixedKeys := map[string]bool{"server_url": true, "listen_addr": true, "metrics_listen_addr": true, "grpc_listen_addr": true,
		"grpc_allow_insecure": true, "trusted_proxies": true, "unix_socket": true, "unix_socket_permission": true,
		"disable_check_updates": true, "tls_cert_path": true, "tls_key_path": true, "acme_url": true, "acme_email": true,
		"tls_letsencrypt_hostname": true, "tls_letsencrypt_cache_dir": true, "tls_letsencrypt_listen": true}
	keys := make([]string, 0, len(doc))
	for k := range doc {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := doc[k]
		sub, _ := v.(map[string]any)
		switch {
		case fixedKeys[k] || fixedSections[k]:
			ignore(k, "fixed")
		case k == "tuning":
			ignore(k, "unsupported")
		case k == "ephemeral_node_inactivity_timeout":
			set("node", "ephemeral_inactivity_timeout", fmt.Sprint(v))
		case k == "dns" && sub != nil:
			for _, kk := range sortedKeys(sub) {
				vv := sub[kk]
				switch kk {
				case "magic_dns", "override_local_dns", "base_domain", "search_domains", "extra_records":
					set("dns", kk, vv)
				case "nameservers":
					set("dns", kk, vv)
				case "extra_records_path":
					ignore("dns."+kk, "unsupported")
				default:
					ignore("dns."+kk, "unknown")
				}
			}
		case k == "oidc" && sub != nil:
			for _, kk := range sortedKeys(sub) {
				vv := sub[kk]
				switch kk {
				case "client_secret":
					// 取り込まない（下の key oidc の案内にまとめる）
				case "issuer", "client_id", "scope", "allowed_domains", "allowed_users", "allowed_groups",
					"pkce", "email_verified_required", "use_expiry_from_token", "extra_params":
					set("oidc", kk, vv)
				case "only_start_if_oidc_is_available":
					ignore("oidc."+kk, "fixed")
				case "client_secret_path":
					ignore("oidc."+kk, "unsupported")
				default:
					ignore("oidc."+kk, "unknown")
				}
			}
			// シークレットを取り込まないので、OIDC は常に無効の状態で返す（haas-tenant と同じ）。
			// 案内は 1 件：ファイルにシークレットがあれば key は oidc.client_secret、無ければ oidc。
			set("oidc", "enabled", false)
			key := "oidc"
			if _, ok := sub["client_secret"]; ok {
				key = "oidc.client_secret"
			}
			ignored = append(ignored, map[string]string{"key": key, "reason": "secret",
				"message": "OIDC は無効の状態で取り込みました。保存したあと、OIDC のタブでシークレットを入力して有効にしてください"})
		case k == "node" && sub != nil:
			for _, kk := range sortedKeys(sub) {
				if kk == "expiry" {
					set("node", kk, fmt.Sprint(sub[kk]))
				} else {
					ignore("node."+kk, "unknown")
				}
			}
		case k == "prefixes" && sub != nil:
			for _, kk := range sortedKeys(sub) {
				switch kk {
				case "allocation":
					set("prefixes", kk, sub[kk])
				case "v4", "v6":
					ignore("prefixes."+kk, "fixed")
				default:
					ignore("prefixes."+kk, "unknown")
				}
			}
		case k == "taildrop" && sub != nil:
			if en, ok := sub["enabled"]; ok {
				set("taildrop", "enabled", en)
			}
		case k == "policy" && sub != nil:
			for _, kk := range sortedKeys(sub) {
				if kk == "path" {
					ignore("policy.path", "unsupported")
				} else {
					ignore("policy."+kk, "fixed")
				}
			}
		default:
			ignore(k, "unknown")
		}
	}
	id := headscaleID
	if id == "" {
		id = "example"
	}
	merged, _, fields := mergeSettings(defaultHSettings(id), s, h.BaseDomain, id)
	if bd, ok := s["dns"].(map[string]any)["base_domain"]; ok {
		merged["dns"].(map[string]any)["base_domain"] = bd
	} else if headscaleID == "" {
		// 既定の base_domain は headscale_id から決まるので、ID が分からなければ空にしておく
		merged["dns"].(map[string]any)["base_domain"] = ""
		delete(fields, "dns.base_domain")
	}
	if len(fields) > 0 {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", prefixed(fields))
		return
	}
	writeJSON(w, 200, map[string]any{"settings": merged, "ignored": ignored})
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// exportConfig は settings を Headscale の config.yaml の書式にする（運営が固定するキーも入れ、シークレットは伏せる）。
func (h *HaaS) exportConfig(it *HInstance) string {
	s := it.Settings
	dns, _ := s["dns"].(map[string]any)
	oidc, _ := s["oidc"].(map[string]any)
	node, _ := s["node"].(map[string]any)
	pre, _ := s["prefixes"].(map[string]any)
	td, _ := s["taildrop"].(map[string]any)
	ns, _ := dns["nameservers"].(map[string]any)
	var b strings.Builder
	fmt.Fprintf(&b, "# %s の Headscale の設定（Headscale as a Service が書き出したもの）\n", it.HeadscaleID)
	fmt.Fprintf(&b, "server_url: %s\nlisten_addr: 0.0.0.0:8080\nmetrics_listen_addr: \"\"\ngrpc_allow_insecure: false\n", it.URL)
	b.WriteString("noise:\n  private_key_path: /var/lib/headscale/noise_private.key\n")
	fmt.Fprintf(&b, "prefixes:\n  v4: 100.64.0.0/10\n  v6: fd7a:115c:a1e0::/48\n  allocation: %v\n", pre["allocation"])
	b.WriteString("derp:\n  server:\n    enabled: false\n  urls:\n    - https://controlplane.tailscale.com/derpmap/default\n  paths: []\n  auto_update_enabled: true\n")
	b.WriteString("database:\n  type: sqlite\n  sqlite:\n    path: /var/lib/headscale/db.sqlite\n    write_ahead_log: true\n")
	b.WriteString("policy:\n  mode: database\n")
	fmt.Fprintf(&b, "dns:\n  magic_dns: %v\n  base_domain: %v\n  override_local_dns: %v\n  nameservers:\n    global:\n", dns["magic_dns"], dns["base_domain"], dns["override_local_dns"])
	for _, a := range strList(ns["global"]) {
		fmt.Fprintf(&b, "      - %s\n", a)
	}
	b.WriteString("    split:")
	split, _ := ns["split"].(map[string]any)
	if len(split) == 0 {
		b.WriteString(" {}\n")
	} else {
		b.WriteString("\n")
		for _, d := range sortedKeys(split) {
			fmt.Fprintf(&b, "      %s:\n", d)
			for _, a := range strList(split[d]) {
				fmt.Fprintf(&b, "        - %s\n", a)
			}
		}
	}
	b.WriteString("  search_domains:")
	if sd := strList(dns["search_domains"]); len(sd) == 0 {
		b.WriteString(" []\n")
	} else {
		b.WriteString("\n")
		for _, d := range sd {
			fmt.Fprintf(&b, "    - %s\n", d)
		}
	}
	b.WriteString("  extra_records:")
	if recs, _ := dns["extra_records"].([]any); len(recs) == 0 {
		b.WriteString(" []\n")
	} else {
		b.WriteString("\n")
		for _, r := range recs {
			m, _ := r.(map[string]any)
			fmt.Fprintf(&b, "    - name: %v\n      type: %v\n      value: %v\n", m["name"], m["type"], m["value"])
		}
	}
	if en, _ := oidc["enabled"].(bool); en {
		fmt.Fprintf(&b, "oidc:\n  only_start_if_oidc_is_available: true\n  issuer: %v\n  client_id: %v\n", oidc["issuer"], oidc["client_id"])
		if it.ClientSecret != "" {
			b.WriteString("  client_secret: \"********\"\n")
		}
		fmt.Fprintf(&b, "  scope: [%s]\n", strings.Join(strList(oidc["scope"]), ", "))
		if p, ok := oidc["pkce"].(map[string]any); ok {
			fmt.Fprintf(&b, "  pkce:\n    enabled: %v\n    method: %v\n", p["enabled"], p["method"])
		}
	}
	fmt.Fprintf(&b, "ephemeral_node_inactivity_timeout: %v\n", node["ephemeral_inactivity_timeout"])
	fmt.Fprintf(&b, "taildrop:\n  enabled: %v\n", td["enabled"])
	b.WriteString("log:\n  level: info\n  format: json\nlogtail:\n  enabled: false\ndisable_check_updates: true\n")
	b.WriteString("unix_socket: /var/run/headscale/headscale.sock\nunix_socket_permission: \"0770\"\n")
	return b.String()
}

// --- YAML のごく一部を読む（偽物の取り込み用。入れ子の map、文字列の配列、map の配列、[a, b] と {} だけ） ---

type yamlLine struct {
	indent int
	text   string
	no     int
}

func parseYAML(src string) (map[string]any, error) {
	var lines []yamlLine
	for i, raw := range strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n") {
		t := stripComment(raw)
		if strings.TrimSpace(t) == "" {
			continue
		}
		if strings.Contains(t, "\t") && strings.TrimLeft(t, " \t") != strings.TrimLeft(t, " ") {
			return nil, fmt.Errorf("%d 行目：字下げにタブは使えません", i+1)
		}
		if yamlAnchorRe.MatchString(stripQuoted(t)) {
			return nil, fmt.Errorf("%d 行目：アンカーとエイリアス（& と *）は使えません", i+1)
		}
		ind := len(t) - len(strings.TrimLeft(t, " "))
		lines = append(lines, yamlLine{indent: ind, text: strings.TrimSpace(t), no: i + 1})
	}
	p := &yamlParser{lines: lines}
	if len(lines) == 0 {
		return map[string]any{}, nil
	}
	v, err := p.block(lines[0].indent)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("いちばん外側はキーと値の組にしてください")
	}
	if p.pos < len(p.lines) {
		return nil, fmt.Errorf("%d 行目：字下げがそろっていません", p.lines[p.pos].no)
	}
	return m, nil
}

// stripQuoted は引用符の中を消す（アンカーの検出で、文字列の中の & や * を数えないため）。
func stripQuoted(s string) string {
	var b strings.Builder
	inS, inD := false, false
	for _, r := range s {
		switch {
		case r == '\'' && !inD:
			inS = !inS
		case r == '"' && !inS:
			inD = !inD
		case !inS && !inD:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func stripComment(s string) string {
	inS, inD := false, false
	for i, r := range s {
		switch r {
		case '\'':
			if !inD {
				inS = !inS
			}
		case '"':
			if !inS {
				inD = !inD
			}
		case '#':
			if !inS && !inD && (i == 0 || s[i-1] == ' ') {
				return s[:i]
			}
		}
	}
	return s
}

type yamlParser struct {
	lines []yamlLine
	pos   int
}

func (p *yamlParser) block(indent int) (any, error) {
	if p.pos >= len(p.lines) {
		return nil, nil
	}
	if strings.HasPrefix(p.lines[p.pos].text, "- ") || p.lines[p.pos].text == "-" {
		return p.list(indent)
	}
	return p.mapping(indent)
}

var yamlAnchorRe = regexp.MustCompile(`(^|[\s:\-\[,{])[&*][A-Za-z0-9_.-]+`)

func (p *yamlParser) mapping(indent int) (map[string]any, error) {
	out := map[string]any{}
	for p.pos < len(p.lines) {
		l := p.lines[p.pos]
		if l.indent < indent {
			break
		}
		if l.indent > indent {
			return nil, fmt.Errorf("%d 行目：字下げがそろっていません", l.no)
		}
		k, v, ok := strings.Cut(l.text, ":")
		if !ok || strings.HasPrefix(l.text, "- ") {
			return nil, fmt.Errorf("%d 行目：「キー: 値」の形にしてください", l.no)
		}
		k = unquote(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k == "<<" {
			return nil, fmt.Errorf("%d 行目：マージキー（<<）は使えません", l.no)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("%d 行目：キー %s が重複しています", l.no, k)
		}
		p.pos++
		if v == "" {
			if p.pos < len(p.lines) && (p.lines[p.pos].indent > indent ||
				(p.lines[p.pos].indent == indent && strings.HasPrefix(p.lines[p.pos].text, "- "))) {
				child, err := p.block(p.lines[p.pos].indent)
				if err != nil {
					return nil, err
				}
				out[k] = child
			} else {
				out[k] = nil
			}
			continue
		}
		out[k] = inline(v)
	}
	return out, nil
}

func (p *yamlParser) list(indent int) ([]any, error) {
	out := []any{}
	for p.pos < len(p.lines) {
		l := p.lines[p.pos]
		if l.indent != indent || !(strings.HasPrefix(l.text, "- ") || l.text == "-") {
			break
		}
		item := strings.TrimSpace(strings.TrimPrefix(l.text, "-"))
		if k, v, ok := strings.Cut(item, ":"); ok && !strings.HasPrefix(item, "\"") && !strings.Contains(k, " ") && !strings.Contains(item, "://") {
			// map の配列（- name: x の次の行に type: A などが続く）
			m := map[string]any{unquote(strings.TrimSpace(k)): inline(strings.TrimSpace(v))}
			p.pos++
			inner := indent + 2
			for p.pos < len(p.lines) && p.lines[p.pos].indent == inner && !strings.HasPrefix(p.lines[p.pos].text, "- ") {
				kk, vv, ok := strings.Cut(p.lines[p.pos].text, ":")
				if !ok {
					return nil, fmt.Errorf("%d 行目：「キー: 値」の形にしてください", p.lines[p.pos].no)
				}
				m[unquote(strings.TrimSpace(kk))] = inline(strings.TrimSpace(vv))
				p.pos++
			}
			out = append(out, m)
			continue
		}
		out = append(out, inline(item))
		p.pos++
	}
	return out, nil
}

func inline(v string) any {
	switch {
	case v == "{}":
		return map[string]any{}
	case v == "[]":
		return []any{}
	case strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]"):
		out := []any{}
		for _, x := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(v, "["), "]"), ",") {
			if x = strings.TrimSpace(x); x != "" {
				out = append(out, inline(x))
			}
		}
		return out
	case v == "true":
		return true
	case v == "false":
		return false
	}
	return unquote(v)
}

func unquote(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}
