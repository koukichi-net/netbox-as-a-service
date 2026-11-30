//go:build integration

package integration

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// settings の読み書き：既定値、検査の境界、保存と reconfigure、シークレットの扱い、所有者の確認
func TestSettingsAPI(t *testing.T) {
	e := newEnv(t, envOpts{})
	secret := "oidc-secret-" + strings.Repeat("z", 24)

	// 申請の settings の誤りは 422（fields は settings.<項目>）
	out := e.expectErr(422, "validation_failed", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test",
		"headscale_id": "set-box", "settings": obj{"dns": obj{"base_domain": "set-box.haas.example.test"}, "node": obj{"ephemeral_inactivity_timeout": "65s"}}})
	f := out["error"].(obj)["fields"].(obj)
	if f["settings.dns.base_domain"] == nil || f["settings.node.ephemeral_inactivity_timeout"] == nil {
		t.Fatalf("申請の settings の誤り: %v", f)
	}
	e.expectErr(422, "validation_failed", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test",
		"headscale_id": "set-box", "settings": obj{"unknown": true}})
	// OIDC を有効にするにはシークレットが要る
	out = e.expectErr(422, "validation_failed", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test",
		"headscale_id": "set-box", "settings": obj{"oidc": obj{"enabled": true, "issuer": "https://id.example.com", "client_id": "c"}}})
	if out["error"].(obj)["fields"].(obj)["settings.oidc.client_secret"] == nil {
		t.Fatalf("シークレットなしの OIDC: %v", out)
	}

	// settings を省いた申請は既定値
	id := e.create("u1", "set-box")["id"].(string)
	st := e.getSettings(id)
	if dig(st, "dns", "base_domain") != "set-box.tailnet.internal" || dig(st, "oidc", "client_secret_set") != false ||
		dig(st, "node", "ephemeral_inactivity_timeout") != "30m" || !reflect.DeepEqual(dig(st, "dns", "nameservers", "global"), []any{"1.1.1.1"}) {
		t.Fatalf("既定の settings: %v", st)
	}
	// running でなければ保存できない
	e.expectErr(409, "invalid_state", "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": obj{}}))
	e.approve(id)
	e.mustComplete(e.mustClaim("w1", "provision"), "0.29.8")

	// 検査の境界（API を通して）
	cases := []struct {
		settings obj
		field    string
	}{
		{obj{"dns": obj{"base_domain": "set-box.haas.example.test"}}, "settings.dns.base_domain"},
		{obj{"dns": obj{"base_domain": "haas.example.test"}}, "settings.dns.base_domain"},
		{obj{"dns": obj{"base_domain": "x.set-box.haas.example.test"}}, "settings.dns.base_domain"},
		{obj{"dns": obj{"override_local_dns": true, "nameservers": obj{"global": []string{}}}}, "settings.dns.nameservers.global"},
		{obj{"dns": obj{"nameservers": obj{"global": []string{"dns.google"}}}}, "settings.dns.nameservers.global[0]"},
		{obj{"dns": obj{"extra_records": []obj{{"name": "a.example", "type": "TXT", "value": "x"}}}}, "settings.dns.extra_records[0].type"},
		{obj{"oidc": obj{"enabled": true, "issuer": "http://id.example.com", "client_id": "c", "client_secret": "s"}}, "settings.oidc.issuer"},
		{obj{"oidc": obj{"scope": []string{"profile"}}}, "settings.oidc.scope"},
		{obj{"oidc": obj{"pkce": obj{"method": "S384"}}}, "settings.oidc.pkce.method"},
		{obj{"node": obj{"expiry": "1.5h"}}, "settings.node.expiry"},
		{obj{"node": obj{"ephemeral_inactivity_timeout": "65s"}}, "settings.node.ephemeral_inactivity_timeout"},
		{obj{"prefixes": obj{"allocation": "linear"}}, "settings.prefixes.allocation"},
		{obj{"dns": obj{"nope": 1}}, "settings"},
	}
	for _, c := range cases {
		out := e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": c.settings}))
		if out["error"].(obj)["fields"].(obj)[c.field] == nil {
			t.Errorf("%v: %s が誤りにならない: %v", c.settings, c.field, out)
		}
	}
	// 上限ちょうどは通る（extra_records 500 件）。256 KiB を超える settings は 422
	recs := make([]obj, 500)
	for i := range recs {
		recs[i] = obj{"name": "h" + strings.Repeat("x", i%50) + ".set.example", "type": "A", "value": "100.64.0.1"}
	}
	e.putSettings(id, "u1", obj{"dns": obj{"extra_records": recs}})
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/settings",
		user("u1", obj{"settings": obj{"dns": obj{"extra_records": append(recs, obj{"name": "x.example", "type": "A", "value": "100.64.0.2"})}}}))
	big := make([]string, 1100)
	for i := range big {
		big[i] = strings.Repeat("g", 255)
	}
	out = e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": obj{"oidc": obj{"allowed_groups": big}}}))
	if msg, _ := out["error"].(obj)["fields"].(obj)["settings"].(string); !strings.Contains(msg, "256 KiB") {
		t.Fatalf("256 KiB を超える settings: %v", out["error"].(obj)["fields"])
	}
	// 上限の個数（allowed_groups 1000 件）を超えると、大きさに収まっていても 422
	out = e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": obj{"oidc": obj{"allowed_groups": big[:1001]}}}))
	if out["error"].(obj)["fields"].(obj)["settings.oidc.allowed_groups"] == nil {
		t.Fatalf("allowed_groups の個数: %v", out["error"].(obj)["fields"])
	}
	// 検査に落ちた変更は状態を変えない
	if st := e.status(id); st != "running" {
		t.Fatalf("検査に落ちたのに状態が変わった: %s", st)
	}

	// 所有者の確認：他人は 403、管理者はよい
	e.expectErr(403, "forbidden", "PUT", "/v1/instances/"+id+"/settings", user("u2", obj{"settings": obj{}}))

	// シークレット付きで OIDC を有効にする。応答は {instance, settings} で、シークレットは client_secret_set だけ
	oidc := obj{"enabled": true, "issuer": "https://id.example.com/realms/acme", "client_id": "headscale", "client_secret": secret,
		"allowed_domains": []string{"Example.com"}, "extra_params": obj{"domain_hint": "example.com"}}
	out = e.putSettings(id, "u1", obj{"oidc": oidc, "dns": obj{"base_domain": "Acme.Tailnet.Internal."}})
	if dig(out, "instance", "status") != "updating" || dig(out, "settings", "oidc", "client_secret_set") != true ||
		dig(out, "settings", "dns", "base_domain") != "acme.tailnet.internal" ||
		!reflect.DeepEqual(dig(out, "settings", "oidc", "allowed_domains"), []any{"example.com"}) {
		t.Fatalf("PUT の応答: %v", out)
	}
	if _, ok := dig(out, "settings", "oidc").(obj)["client_secret"]; ok {
		t.Fatal("応答に client_secret の項目がある")
	}
	j := e.mustClaim("w1", "reconfigure")
	uc := dig(j, "instance", "user_config").(obj)
	if dig(uc, "oidc", "client_secret") != secret || dig(uc, "oidc", "issuer") != "https://id.example.com/realms/acme" ||
		dig(uc, "oidc", "client_id") != "headscale" || dig(uc, "dns", "base_domain") != "acme.tailnet.internal" ||
		dig(uc, "oidc", "extra_params", "domain_hint") != "example.com" || dig(uc, "oidc", "pkce", "method") != "S256" {
		t.Fatalf("user_config: %v", uc)
	}
	e.mustComplete(j, "")
	// DB には暗号化して入る（settings の JSON にも平文の列にも入らない）
	var settingsJSON, enc []byte
	if err := e.db.QueryRow("SELECT settings, oidc_client_secret_enc FROM instances WHERE id = ?", id).Scan(&settingsJSON, &enc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(settingsJSON), secret) || strings.Contains(string(settingsJSON), "client_secret\"") || len(enc) == 0 ||
		strings.Contains(string(enc), secret) {
		t.Fatalf("DB の保存: %s", settingsJSON)
	}

	// 管理者も変えられる。シークレットを省くと今の値を残す（空文字も同じ）
	e.must(200, "PUT", "/v1/instances/"+id+"/settings", admin("admin1", obj{"settings": obj{"oidc": obj{"enabled": true,
		"issuer": "https://id.example.com/realms/acme", "client_id": "headscale2", "client_secret": ""}}}))
	j = e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "oidc", "client_secret") != secret || dig(j, "instance", "user_config", "oidc", "client_id") != "headscale2" {
		t.Fatalf("省いたシークレットを残さない: %v", dig(j, "instance", "user_config", "oidc", "client_id"))
	}
	e.mustComplete(j, "")
	if st := e.getSettings(id); dig(st, "oidc", "client_secret_set") != true || dig(st, "oidc", "client_id") != "headscale2" {
		t.Fatalf("GET settings: %v", st)
	}
	// OIDC を外してもシークレットは残る（また有効にするときに入れ直さなくてよい）
	e.putSettings(id, "u1", obj{})
	j = e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "oidc") != nil {
		t.Fatal("無効な OIDC を user_config に書いた")
	}
	e.mustComplete(j, "")
	if st := e.getSettings(id); dig(st, "oidc", "enabled") != false || dig(st, "oidc", "client_secret_set") != true {
		t.Fatalf("OIDC を外したあと: %v", st)
	}

	// 履歴にシークレットを残さず、変わった項目と、シークレットを変えたかだけを残す
	ev := e.must(200, "GET", "/v1/instances/"+id+"/events", nil)["items"].([]any)
	var changes []obj
	for _, x := range ev {
		if x.(obj)["type"] == "settings_changed" {
			changes = append(changes, x.(obj)["detail"].(obj))
		}
	}
	if len(changes) != 4 || changes[1]["client_secret_changed"] != true || !reflect.DeepEqual(changes[1]["changed"], []any{"dns", "oidc"}) ||
		changes[2]["client_secret_changed"] != false {
		t.Fatalf("settings_changed の履歴: %v", changes)
	}
	// 他人の読み出し（user で actor を付けたとき）は 403。付けなければ呼び出し元のポータルに任せる
	e.expectErr(403, "forbidden", "GET", "/v1/instances/"+id+"/settings?actor_id=u2&actor_role=user", nil)
	e.expectErr(404, "not_found", "GET", "/v1/instances/nope/settings", nil)
	e.noSecrets(secret)
}

// 設定ファイルの取り込み（下書きだけ）と書き出し、その往復
func TestImportExport(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "io-box")["id"].(string)
	e.approve(id)
	e.mustComplete(e.mustClaim("w1", "provision"), "0.29.8")
	secret := "pasted-secret-" + strings.Repeat("p", 20)

	cfg := `
server_url: https://evil.example.com
listen_addr: 0.0.0.0:443
policy:
  mode: file
  path: /etc/passwd
dns:
  magic_dns: true
  base_domain: corp.tailnet.internal
  override_local_dns: true
  nameservers:
    global: [9.9.9.9]
    split:
      corp.example.com: [10.0.0.53]
  extra_records:
    - {name: nas.corp.tailnet.internal, type: A, value: 100.64.0.9}
  extra_records_path: /etc/shadow
oidc:
  issuer: https://id.example.com
  client_id: headscale
  client_secret: ` + secret + `
  client_secret_path: /etc/shadow
  expiry: 180d
node:
  expiry: 90d
randomize_client_port: true
mystery: 1
`
	out := e.must(200, "POST", "/v1/settings/import", obj{"config_yaml": cfg, "headscale_id": "io-box"})
	st := out["settings"].(obj)
	if dig(st, "dns", "base_domain") != "corp.tailnet.internal" || dig(st, "oidc", "enabled") != false || dig(st, "oidc", "issuer") != "https://id.example.com" ||
		dig(st, "node", "expiry") != "90d" || dig(st, "oidc", "client_secret_set") != false {
		t.Fatalf("取り込んだ settings: %v", st)
	}
	reasons := map[string]string{}
	for _, x := range out["ignored"].([]any) {
		reasons[x.(obj)["key"].(string)] = x.(obj)["reason"].(string)
		if x.(obj)["message"] == "" {
			t.Errorf("説明がない: %v", x)
		}
	}
	want := map[string]string{"server_url": "fixed", "listen_addr": "fixed", "policy": "fixed", "dns.extra_records_path": "fixed",
		"oidc.client_secret": "secret", "oidc.client_secret_path": "fixed", "oidc.expiry": "unsupported", "randomize_client_port": "unsupported",
		"mystery": "unknown"}
	if !reflect.DeepEqual(reasons, want) {
		t.Fatalf("ignored が違う\n got %v\nwant %v", reasons, want)
	}
	// 取り込みは保存しない
	if cur := e.getSettings(id); dig(cur, "dns", "base_domain") != "io-box.tailnet.internal" || e.status(id) != "running" {
		t.Fatalf("取り込みで保存された: %v", cur)
	}
	// 取り込みの誤り
	out = e.expectErr(422, "validation_failed", "POST", "/v1/settings/import", obj{"config_yaml": "dns:\n  base_domain: io-box.haas.example.test\n", "headscale_id": "io-box"})
	if out["error"].(obj)["fields"].(obj)["settings.dns.base_domain"] == nil {
		t.Fatalf("取り込みの検査: %v", out)
	}
	out = e.expectErr(422, "validation_failed", "POST", "/v1/settings/import", obj{"config_yaml": "dns: [\n"})
	if out["error"].(obj)["fields"].(obj)["config_yaml"] == nil {
		t.Fatalf("壊れた YAML: %v", out)
	}
	e.expectErr(422, "validation_failed", "POST", "/v1/settings/import", obj{"config_yaml": "dns: {}", "headscale_id": "Bad_ID"})
	e.expectErr(422, "validation_failed", "POST", "/v1/settings/import", obj{"config_yaml": strings.Repeat("#", 256<<10+1)})
	// ID なしでも取り込める（申請の画面。base_domain は空 = 既定値）
	out = e.must(200, "POST", "/v1/settings/import", obj{"config_yaml": "taildrop:\n  enabled: false\n"})
	if dig(out, "settings", "dns", "base_domain") != "" || dig(out, "settings", "taildrop", "enabled") != false {
		t.Fatalf("ID なしの取り込み: %v", out)
	}

	// 下書きにシークレットを足して保存する（利用者が OIDC の画面で入れ直す想定）
	// 下書きはそのまま保存できる（OIDC は無効の下書き。シークレットが無くても検査に通る）
	e.putSettings(id, "u1", st)
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	if cur := e.getSettings(id); dig(cur, "dns", "base_domain") != "corp.tailnet.internal" || dig(cur, "oidc", "enabled") != false {
		t.Fatalf("下書きをそのまま保存した結果: %v", cur)
	}
	// OIDC のタブでシークレットを入れて有効にする
	draft := st
	draft["oidc"].(obj)["client_secret"] = secret
	draft["oidc"].(obj)["enabled"] = true
	e.putSettings(id, "u1", draft)
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")

	// 書き出し：text/yaml、運営の固定値は実際の値、シークレットは伏せる
	code, raw := e.rawAs(adminTok, "GET", "/v1/instances/"+id+"/config", nil)
	if code != 200 {
		t.Fatalf("書き出し: %d %s", code, raw)
	}
	text := string(raw)
	if strings.Contains(text, secret) || !strings.Contains(text, `client_secret: '********'`) && !strings.Contains(text, `client_secret: "********"`) {
		t.Fatalf("シークレットを伏せていない:\n%s", text)
	}
	for _, want := range []string{"server_url: http://io-box.haas.example.test:8080\n", "  - 198.18.20.2/32\n", "  mode: database\n",
		"  base_domain: corp.tailnet.internal\n", "  issuer: https://id.example.com\n", "listen_addr: 0.0.0.0:8080\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("書き出しに %q がない:\n%s", want, text)
		}
	}
	if strings.Contains(text, "evil") || strings.Contains(text, "/etc/passwd") || strings.Contains(text, "/etc/shadow") {
		t.Fatalf("取り込まなかった値が書き出しに入った:\n%s", text)
	}
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		t.Fatalf("書き出しが YAML でない: %v", err)
	}
	resp, ct := e.rawWithType(adminTok, "/v1/instances/"+id+"/config")
	if ct != "text/yaml; charset=utf-8" || resp != 200 {
		t.Fatalf("Content-Type: %d %q", resp, ct)
	}
	// 書き出したものを取り込むと、保存した settings に戻る（往復）
	out = e.must(200, "POST", "/v1/settings/import", obj{"config_yaml": text, "headscale_id": "io-box"})
	cur := e.getSettings(id)
	back := out["settings"].(obj)
	// 取り込みはシークレットを持たないので、OIDC は無効の下書きになる。それ以外は同じ
	if back["oidc"].(obj)["enabled"] != false {
		t.Fatalf("取り込みで OIDC が有効になった: %v", back["oidc"])
	}
	back["oidc"].(obj)["client_secret_set"] = cur["oidc"].(obj)["client_secret_set"]
	back["oidc"].(obj)["enabled"] = cur["oidc"].(obj)["enabled"]
	if !reflect.DeepEqual(back, cur) {
		t.Fatalf("往復で変わった\n got %v\nwant %v", back, cur)
	}
	for _, x := range out["ignored"].([]any) {
		if r := x.(obj)["reason"]; r != "fixed" && r != "secret" {
			t.Errorf("書き出したものの取り込みで固定以外の理由: %v", x)
		}
	}
	// 他人は書き出せない（actor を付けたとき）
	e.expectErr(403, "forbidden", "GET", "/v1/instances/"+id+"/config?actor_id=u2&actor_role=user", nil)
	e.expectErr(404, "not_found", "GET", "/v1/instances/nope/config", nil)
	e.noSecrets(secret)
}

// control：haas-control だけが呼べ、持ち主（か管理者）にだけ API キーを渡す。running と updating 以外は 409
func TestControl(t *testing.T) {
	e := newEnv(t, envOpts{})
	ctl := func(id, actorID, role string) (int, obj) {
		q := "?actor_id=" + actorID
		if role != "" {
			q += "&actor_role=" + role
		}
		return e.callAs(ctrlTok, "GET", "/v1/instances/"+id+"/control"+q, nil)
	}
	id := e.create("u1", "ctl-box")["id"].(string)
	if code, out := ctl(id, "u1", "user"); code != 409 || errCode(out) != "not_running" {
		t.Fatalf("pending の control: %d %v", code, out)
	}
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	if code, out := ctl(id, "u1", "user"); code != 409 || errCode(out) != "not_running" {
		t.Fatalf("provisioning の control: %d %v", code, out)
	}
	apiKey := "hskey-api-CtLpReFiX123-" + strings.Repeat("c", 64)
	e.must(204, "POST", jobPath(j, "complete"), report(j, "w1", obj{"result": obj{"headscale_version": "0.29.8", "api_key": apiKey}}))

	code, out := ctl(id, "u1", "user")
	if code != 200 {
		t.Fatalf("持ち主の control: %d %v", code, out)
	}
	want := obj{"headscale_id": "ctl-box", "status": "running", "base_url": "http://haas-t-ctl-box-headscale:8080",
		"api_key": apiKey, "api_key_prefix": "CtLpReFiX123"}
	if !reflect.DeepEqual(out, want) {
		t.Fatalf("control の応答\n got %v\nwant %v", out, want)
	}
	if code, out := ctl(id, "admin9", "admin"); code != 200 || out["api_key"] != apiKey {
		t.Fatalf("管理者の control: %d", code)
	}
	if code, out := ctl(id, "u2", "user"); code != 403 || errCode(out) != "forbidden" || out["api_key"] != nil {
		t.Fatalf("他人の control: %d %v", code, out)
	}
	if code, out := ctl(id, "u1", ""); code != 422 {
		t.Fatalf("役割なしの control: %d %v", code, out)
	}
	if code, out := ctl(id, "", "user"); code != 422 {
		t.Fatalf("actor_id なしの control: %d %v", code, out)
	}
	if code, _ := ctl("01JXXXXXXXXXXXXXXXXXXXXXXX", "u1", "user"); code != 404 {
		t.Fatalf("無いインスタンス: %d", code)
	}
	// updating でも返す（再起動の間も Headscale の API を使えるかは haas-control が判断する）
	e.putSettings(id, "u1", obj{"taildrop": obj{"enabled": false}})
	if code, out := ctl(id, "u1", "user"); code != 200 || out["status"] != "updating" {
		t.Fatalf("updating の control: %d %v", code, out)
	}
	j = e.mustClaim("w1", "reconfigure")
	e.mustComplete(j, "")
	// failed・deleting は 409
	e.must(200, "DELETE", "/v1/instances/"+id, user("u1", nil))
	if code, out := ctl(id, "u1", "user"); code != 409 || errCode(out) != "not_running" {
		t.Fatalf("deleting の control: %d %v", code, out)
	}
	j = e.mustClaim("w1", "destroy")
	e.failJob(j, "w1", "x", false)
	if code, out := ctl(id, "u1", "user"); code != 409 || errCode(out) != "not_running" {
		t.Fatalf("failed の control: %d %v", code, out)
	}

	// API キーなしで complete した（来ないはずだが）なら 409 api_key_unavailable
	id2 := e.create("u1", "ctl-box2")["id"].(string)
	e.approve(id2)
	e.mustComplete(e.mustClaim("w1", "provision"), "0.29.8")
	if code, out := ctl(id2, "u1", "user"); code != 409 || errCode(out) != "api_key_unavailable" {
		t.Fatalf("API キーなし: %d %v", code, out)
	}
	// 不正な形の API キーは 422（ジョブはそのまま）
	id3 := e.create("u1", "ctl-box3")["id"].(string)
	e.approve(id3)
	j = e.mustClaim("w1", "provision")
	e.expectErr(422, "validation_failed", "POST", jobPath(j, "complete"), report(j, "w1", obj{"result": obj{"api_key": "a b\nc"}}))
	// やり直しの provision で新しいキーが来たら置き換える。destroy の結果のキーは使わない
	e.failJob(j, "w1", "x", false)
	e.must(200, "POST", "/v1/instances/"+id3+"/retry", obj{"actor_id": "admin1"})
	j = e.mustClaim("w1", "provision")
	legacy := "abcdefg." + strings.Repeat("l", 32)
	e.must(204, "POST", jobPath(j, "complete"), report(j, "w1", obj{"result": obj{"api_key": legacy}}))
	if code, out := ctl(id3, "u1", "user"); code != 200 || out["api_key"] != legacy || out["api_key_prefix"] != "abcdefg" {
		t.Fatalf("古い形の API キー: %d %v", code, out)
	}

	// API キーは instance・履歴・ログに出さない
	for _, x := range []string{id, id3} {
		inst := e.instance(x)
		for k := range inst {
			if strings.Contains(k, "api_key") {
				t.Errorf("instance に %s がある", k)
			}
		}
	}
	e.noSecrets(apiKey, legacy)
	// control の応答はキャッシュさせない
	_, hdr := e.rawHeader(ctrlTok, "/v1/instances/"+id3+"/control?actor_id=u1&actor_role=user")
	if hdr != "no-store" {
		t.Errorf("Cache-Control = %q", hdr)
	}
}

// 接続を直す（POST /v1/instances/{id}/reconfigure）：settings を変えずに reconfigure を積み、作り直した API キーを受け取る
func TestRepair(t *testing.T) {
	e := newEnv(t, envOpts{})
	secret := "repair-secret-" + strings.Repeat("r", 20)
	key1 := "hskey-api-RePaIr000001-" + strings.Repeat("1", 64)
	key2 := "hskey-api-RePaIr000002-" + strings.Repeat("2", 64)
	id := e.createWith("u1", "rep-box", obj{"oidc": obj{"enabled": true, "issuer": "https://id.example.com", "client_id": "c", "client_secret": secret}})["id"].(string)
	// running でなければ 409
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/reconfigure", user("u1", nil))
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	e.must(204, "POST", jobPath(j, "complete"), report(j, "w1", obj{"result": obj{"headscale_version": "0.29.8", "api_key": key1}}))
	before := e.getSettings(id)

	// 権限：他人は 403、user-portal のトークンで admin を名乗ると 403、役割なしは 422
	e.expectErr(403, "forbidden", "POST", "/v1/instances/"+id+"/reconfigure", user("u2", nil))
	if code, out := e.callAs(userTok, "POST", "/v1/instances/"+id+"/reconfigure", admin("u1", nil)); code != 403 || errCode(out) != "forbidden" {
		t.Fatalf("user-portal で admin を名乗った修復: %d %v", code, out)
	}
	e.expectErr(422, "validation_failed", "POST", "/v1/instances/"+id+"/reconfigure", obj{"actor_id": "u1"})

	// 持ち主が頼むと updating になり、settings そのままの reconfigure が積まれる
	if code, out := e.callAs(userTok, "POST", "/v1/instances/"+id+"/reconfigure", user("u1", nil)); code != 200 || dig(out, "instance", "status") != "updating" {
		t.Fatalf("修復: %d %v", code, out)
	}
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/reconfigure", user("u1", nil))
	j = e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "oidc", "client_secret") != secret || dig(j, "instance", "user_config", "oidc", "issuer") != "https://id.example.com" {
		t.Fatalf("修復のジョブの user_config: %v", dig(j, "instance", "user_config", "oidc", "issuer"))
	}
	// provisioner がキーを作り直して返す
	e.must(204, "POST", jobPath(j, "complete"), report(j, "w1", obj{"result": obj{"api_key": key2}}))
	_, c := e.callAs(ctrlTok, "GET", "/v1/instances/"+id+"/control?actor_id=u1&actor_role=user", nil)
	if c["api_key"] != key2 || c["api_key_prefix"] != "RePaIr000002" {
		t.Fatalf("作り直したキーにならない: %v", c["api_key_prefix"])
	}
	if !reflect.DeepEqual(e.getSettings(id), before) || e.status(id) != "running" {
		t.Fatal("修復で settings が変わった")
	}

	// reconfigure のたびに同じキーが返っても上書きでき、履歴の「保存した」は増えない
	for range 2 {
		e.must(200, "POST", "/v1/instances/"+id+"/reconfigure", admin("admin1", nil))
		j = e.mustClaim("w1", "reconfigure")
		e.must(204, "POST", jobPath(j, "complete"), report(j, "w1", obj{"result": obj{"api_key": key2}}))
	}
	_, c = e.callAs(ctrlTok, "GET", "/v1/instances/"+id+"/control?actor_id=u1&actor_role=user", nil)
	if c["api_key"] != key2 {
		t.Fatal("同じキーを受け取ったあとにキーが変わった")
	}
	stored := 0
	repairs := 0
	for _, x := range e.must(200, "GET", "/v1/instances/"+id+"/events", nil)["items"].([]any) {
		ev := x.(obj)
		if ev["type"] == "repair_requested" {
			repairs++
		}
		if dig(ev, "detail", "api_key_stored") == true {
			stored++
		}
	}
	if stored != 2 || repairs != 3 {
		t.Fatalf("履歴：キーの保存 %d 回（2 回のはず）、修復 %d 回（3 回のはず）", stored, repairs)
	}

	// 修復の reconfigure が巻き戻されても、settings とシークレットは今のまま（変更前の控えを作っていない）
	e.must(200, "POST", "/v1/instances/"+id+"/reconfigure", user("u1", nil))
	j = e.mustClaim("w1", "reconfigure")
	e.must(204, "POST", jobPath(j, "fail"), report(j, "w1", obj{"error": "起動しない", "rolled_back": true}))
	if e.status(id) != "running" || !reflect.DeepEqual(e.getSettings(id), before) {
		t.Fatalf("修復の巻き戻しで settings が変わった: %v", e.getSettings(id))
	}
	e.putSettings(id, "u1", obj{"oidc": obj{"enabled": true, "issuer": "https://id.example.com", "client_id": "c"}, "taildrop": obj{"enabled": false}})
	j = e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "oidc", "client_secret") != secret {
		t.Fatal("修復の巻き戻しのあと、シークレットが変わった")
	}
	e.mustComplete(j, "")
	// 修復が失敗して failed になったら、retry で reconfigure をやり直す（settings はそのまま）
	e.must(200, "POST", "/v1/instances/"+id+"/reconfigure", user("u1", nil))
	j = e.mustClaim("w1", "reconfigure")
	e.failJob(j, "w1", "x", false)
	if inst := e.instance(id); inst["status"] != "failed" || inst["failed_job_type"] != "reconfigure" {
		t.Fatalf("修復の失敗: %v", inst)
	}
	e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	e.noSecrets(secret, key1, key2)
}

// 中身が同じ PUT はジョブを積まない。変更と修復は前の受け付けから SETTINGS_MIN_INTERVAL の間は 429
func TestSettingsNoopAndInterval(t *testing.T) {
	e := newEnv(t, envOpts{minInterval: 30 * time.Second})
	secret := "noop-secret-" + strings.Repeat("n", 20)
	id := e.create("u1", "noop-box")["id"].(string)
	e.approve(id)
	e.mustComplete(e.mustClaim("w1", "provision"), "0.29.8")
	events := func() int { return len(e.eventTypes(id)) }

	// 既定値と同じ中身（省いた項目は既定値なので {} も同じ）
	n := events()
	for _, st := range []obj{{}, {"dns": obj{"base_domain": "NOOP-BOX.tailnet.internal."}}, e.getSettings(id)} {
		out := e.putSettings(id, "u1", st)
		if dig(out, "instance", "status") != "running" || dig(out, "settings", "dns", "base_domain") != "noop-box.tailnet.internal" {
			t.Fatalf("同じ中身の PUT: %v", out)
		}
	}
	if e.claim("w1") != nil || events() != n {
		t.Fatal("同じ中身の PUT でジョブか履歴が増えた")
	}

	// 変更を受け付けたら、30 秒は次の変更も修復も 429（Retry-After 付き）
	oidc := obj{"enabled": true, "issuer": "https://id.example.com", "client_id": "c", "client_secret": secret}
	e.putSettings(id, "u1", obj{"oidc": oidc})
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	out := e.expectErr(429, "too_many_requests", "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": obj{"oidc": oidc, "taildrop": obj{"enabled": false}}}))
	if !strings.Contains(out["error"].(obj)["message"].(string), "秒") {
		t.Errorf("429 の文: %v", out)
	}
	e.expectErr(429, "too_many_requests", "POST", "/v1/instances/"+id+"/reconfigure", user("u1", nil))
	_, hdr := e.postHeader(userTok, "/v1/instances/"+id+"/reconfigure", user("u1", nil), "Retry-After")
	if hdr == "" || hdr == "0" {
		t.Errorf("Retry-After = %q", hdr)
	}
	// 同じシークレット・同じ中身は、間隔の中でも 200（ジョブは積まない）
	n = events()
	e.putSettings(id, "u1", obj{"oidc": oidc})
	if e.claim("w1") != nil || events() != n {
		t.Fatal("同じシークレットの PUT でジョブか履歴が増えた")
	}
	// 30 秒たてば受け付ける
	e.clock.Advance(31 * time.Second)
	oidc["client_secret"] = secret + "-2" // シークレットだけの変更もジョブを積む
	e.putSettings(id, "u1", obj{"oidc": oidc})
	j := e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "oidc", "client_secret") != secret+"-2" {
		t.Fatal("シークレットだけの変更が届かない")
	}
	e.mustComplete(j, "")
	e.clock.Advance(31 * time.Second)
	e.must(200, "POST", "/v1/instances/"+id+"/reconfigure", user("u1", nil))
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	// 間隔はインスタンスごと
	id2 := e.create("u1", "noop-box2")["id"].(string)
	e.approve(id2)
	e.mustComplete(e.mustClaim("w1", "provision"), "0.29.8")
	e.putSettings(id2, "u1", changedSettings())
	e.noSecrets(secret)
}

// admin-portal 以外のトークンの読み出しは actor_id と actor_role=user が必須（所有者本人だけ）
func TestReadRequiresActor(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "read-box")["id"].(string)
	for _, path := range []string{"/settings", "/config"} {
		for q, want := range map[string]int{"": 422, "?actor_id=u1": 422, "?actor_role=user": 422, "?actor_id=u2&actor_role=user": 403,
			"?actor_id=u1&actor_role=admin": 403, "?actor_id=u1&actor_role=user": 200} {
			if code, _ := e.rawAs(userTok, "GET", "/v1/instances/"+id+path+q, nil); code != want {
				t.Errorf("user-portal で %s%s: %d, want %d", path, q, code, want)
			}
		}
		// admin-portal のトークンは省いてよい
		if code, _ := e.rawAs(adminTok, "GET", "/v1/instances/"+id+path, nil); code != 200 {
			t.Errorf("admin-portal で %s: %d", path, code)
		}
	}
}
