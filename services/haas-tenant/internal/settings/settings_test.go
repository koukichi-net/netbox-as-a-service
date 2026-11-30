package settings

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

const host = "box.haas.example.test"

func opts() ValidateOptions { return ValidateOptions{ServerHost: host, SecretSet: true} }

func mustParse(t *testing.T, raw string) (Settings, *string) {
	t.Helper()
	s, secret, err := Parse([]byte(raw), "box")
	if err != nil {
		t.Fatalf("Parse(%s): %v", raw, err)
	}
	return s, secret
}

func TestDefaults(t *testing.T) {
	s, secret := mustParse(t, `{}`)
	if secret != nil {
		t.Fatal("secret")
	}
	want := `{"dns":{"magic_dns":true,"base_domain":"box.tailnet.internal","override_local_dns":false,` +
		`"nameservers":{"global":["1.1.1.1"],"split":{}},"search_domains":[],"extra_records":[]},` +
		`"oidc":{"enabled":false,"issuer":"","client_id":"","client_secret_set":false,"scope":["openid","profile","email"],` +
		`"allowed_domains":[],"allowed_users":[],"allowed_groups":[],"pkce":{"enabled":true,"method":"S256"},` +
		`"email_verified_required":true,"use_expiry_from_token":false,"extra_params":{}},` +
		`"node":{"expiry":"0","ephemeral_inactivity_timeout":"30m"},"prefixes":{"allocation":"sequential"},"taildrop":{"enabled":true}}`
	b, _ := json.Marshal(s)
	if string(b) != want {
		t.Fatalf("既定値が違う\n got %s\nwant %s", b, want)
	}
	if errs := s.Validate(opts()); errs != nil {
		t.Fatalf("既定値が検査に通らない: %v", errs)
	}
	// 空の本文と null も既定値
	for _, raw := range []string{"", " ", "null"} {
		if s2, _, err := Parse([]byte(raw), "box"); err != nil || !reflect.DeepEqual(s2, s) {
			t.Errorf("Parse(%q) = %v %v", raw, s2, err)
		}
	}
}

// 省いた項目は既定値（全体の置き換え）。入れ子の一部だけを送っても、残りは既定値
func TestParsePartial(t *testing.T) {
	s, _ := mustParse(t, `{"oidc":{"pkce":{"enabled":false}},"dns":{"nameservers":{"split":{"Corp.Example.com.":[" 10.0.0.53 "]}}}}`)
	if s.OIDC.PKCE.Enabled || s.OIDC.PKCE.Method != "S256" || !s.DNS.MagicDNS || !reflect.DeepEqual(s.DNS.Nameservers.Global, []string{"1.1.1.1"}) {
		t.Fatalf("一部だけの指定: %+v", s)
	}
	if !reflect.DeepEqual(s.DNS.Nameservers.Split, map[string][]string{"corp.example.com": {"10.0.0.53"}}) {
		t.Fatalf("split を小文字・末尾の . なし・前後の空白なしにそろえない: %v", s.DNS.Nameservers.Split)
	}
	// null の一覧は空に、空の値は既定値に
	s, _ = mustParse(t, `{"dns":{"base_domain":"","search_domains":null,"extra_records":null},"node":{"expiry":"","ephemeral_inactivity_timeout":""},"prefixes":{"allocation":""}}`)
	if s.DNS.BaseDomain != "box.tailnet.internal" || s.DNS.SearchDomains == nil || s.DNS.ExtraRecords == nil ||
		s.Node.Expiry != "0" || s.Node.EphemeralInactivityTimeout != "30m" || s.Prefixes.Allocation != "sequential" {
		t.Fatalf("空の値: %+v", s)
	}
}

func TestParseErrors(t *testing.T) {
	for _, raw := range []string{
		`{"dns":{"magic":true}}`,      // 知らない項目
		`{"unknown":1}`,               // 知らない項目
		`{"dns":{"magic_dns":"yes"}}`, // 型
		`{"node":{"expiry":0}}`,       // 型（文字にする）
		`{"dns":{"extra_records":[{"name":"a","type":"A","value":"1.2.3.4","ttl":60}]}}`,
		`{"dns":`, // 壊れた JSON
		`{} {}`,   // 後ろに余計なもの
		`[]`,
		`{"oidc":{"client_secret":12345}}`,
	} {
		if _, _, err := Parse([]byte(raw), "box"); err == nil {
			t.Errorf("Parse(%s) が通った", raw)
		}
	}
	// 型の誤りの文に値を出さない
	_, _, err := Parse([]byte(`{"oidc":{"client_secret":["s3cr3t-value"]}}`), "box")
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("エラー文に値が出る: %v", err)
	}
	big := `{"oidc":{"allowed_groups":["` + strings.Repeat("a", MaxJSONBytes) + `"]}}`
	if _, _, err := Parse([]byte(big), "box"); err == nil {
		t.Error("256 KiB を超える settings が通った")
	}
}

func TestClientSecret(t *testing.T) {
	s, secret := mustParse(t, `{"oidc":{"enabled":true,"issuer":"https://id.example.com","client_id":"c","client_secret":"s3cr3t","client_secret_set":false}}`)
	if secret == nil || *secret != "s3cr3t" {
		t.Fatalf("secret を取り出さない: %v", secret)
	}
	if s.OIDC.ClientSecret != nil {
		t.Fatal("Settings にシークレットが残っている")
	}
	b, _ := json.Marshal(s)
	if strings.Contains(string(b), "s3cr3t") || strings.Contains(string(b), `"client_secret"`) {
		t.Fatalf("JSON にシークレットが出る: %s", b)
	}
	// client_secret_set の入力は無視する
	s, _ = mustParse(t, `{"oidc":{"client_secret_set":true}}`)
	if s.OIDC.ClientSecretSet {
		t.Error("client_secret_set の入力を受け付けた")
	}
	// 空のシークレットは送られなかったのと同じ
	if _, secret = mustParse(t, `{"oidc":{"client_secret":""}}`); secret != nil {
		t.Error("空のシークレットを値として扱った")
	}
	if errs := ValidateSecret(strings.Repeat("a", MaxClientSecretLen)); errs != nil {
		t.Errorf("上限ちょうどのシークレット: %v", errs)
	}
	for _, bad := range []string{strings.Repeat("a", MaxClientSecretLen+1), "a\nb", "a\x00b"} {
		if errs := ValidateSecret(bad); errs == nil {
			t.Errorf("ValidateSecret(%.20q) が通った", bad)
		}
	}
}

// validate は raw を読んで検査し、誤りのパスの一覧を返す。
func validate(t *testing.T, raw string, o ValidateOptions) Errors {
	t.Helper()
	s, _ := mustParse(t, raw)
	return s.Validate(o)
}

func expectOK(t *testing.T, raw string) {
	t.Helper()
	if errs := validate(t, raw, opts()); errs != nil {
		t.Errorf("通るはず: %s\n  %v", raw, errs)
	}
}

func expectErr(t *testing.T, raw, path string) {
	t.Helper()
	errs := validate(t, raw, opts())
	if _, ok := errs[path]; !ok {
		t.Errorf("%s が誤りになるはず: %s\n  %v", path, raw, errs)
	}
}

func TestValidateBaseDomain(t *testing.T) {
	expectOK(t, `{"dns":{"base_domain":"acme.tailnet.internal"}}`)
	expectOK(t, `{"dns":{"base_domain":"ACME.Example.COM."}}`)                            // 小文字・末尾の . を除く
	expectOK(t, `{"dns":{"base_domain":"x.box.haas.example"}}`)                           // 似ているが別
	expectOK(t, `{"dns":{"base_domain":"other.haas.example.test"}}`)                      // 兄弟（自分の tailnet の中だけの話）
	expectErr(t, `{"dns":{"base_domain":"box.haas.example.test"}}`, "dns.base_domain")    // 同じ
	expectErr(t, `{"dns":{"base_domain":"haas.example.test"}}`, "dns.base_domain")        // 親
	expectErr(t, `{"dns":{"base_domain":"example.test"}}`, "dns.base_domain")             // さらに親
	expectErr(t, `{"dns":{"base_domain":"ts.box.haas.example.test"}}`, "dns.base_domain") // 子
	expectErr(t, `{"dns":{"base_domain":"a_b.example.com"}}`, "dns.base_domain")
	expectErr(t, `{"dns":{"base_domain":"-a.example.com"}}`, "dns.base_domain")
	expectErr(t, `{"dns":{"base_domain":"a..example.com"}}`, "dns.base_domain")
	expectErr(t, `{"dns":{"base_domain":"https://a.example.com"}}`, "dns.base_domain")
	label63 := strings.Repeat("a", 63)
	expectOK(t, fmt.Sprintf(`{"dns":{"base_domain":"%s.example.com"}}`, label63))
	expectErr(t, fmt.Sprintf(`{"dns":{"base_domain":"%sa.example.com"}}`, label63), "dns.base_domain")
	// 253 文字ちょうどは通り、254 文字は通らない
	name253 := strings.Repeat(label63+".", 3) + strings.Repeat("a", 253-64*3)
	if len(name253) != 253 {
		t.Fatal(len(name253))
	}
	expectOK(t, fmt.Sprintf(`{"dns":{"base_domain":"%s"}}`, name253))
	expectErr(t, fmt.Sprintf(`{"dns":{"base_domain":"%sa"}}`, name253), "dns.base_domain")
}

func TestValidateNameservers(t *testing.T) {
	expectOK(t, `{"dns":{"nameservers":{"global":["1.1.1.1","2606:4700:4700::1111","https://dns.nextdns.io/abc123"]}}}`)
	expectOK(t, `{"dns":{"override_local_dns":true,"nameservers":{"global":["9.9.9.9"]}}}`)
	expectErr(t, `{"dns":{"override_local_dns":true,"nameservers":{"global":[]}}}`, "dns.nameservers.global")
	expectOK(t, `{"dns":{"override_local_dns":false,"nameservers":{"global":[]}}}`)
	for i, bad := range []string{"dns.google", "http://dns.example/x", "https://u:p@dns.example/", "https://dns.example/#x", "fe80::1%eth0", "1.1.1"} {
		expectErr(t, fmt.Sprintf(`{"dns":{"nameservers":{"global":["1.1.1.1",%q]}}}`, bad), "dns.nameservers.global[1]")
		_ = i
	}
	many := make([]string, MaxGlobalNS)
	for i := range many {
		many[i] = "1.1.1.1"
	}
	b, _ := json.Marshal(many)
	expectOK(t, `{"dns":{"nameservers":{"global":`+string(b)+`}}}`)
	b, _ = json.Marshal(append(many, "1.1.1.1"))
	expectErr(t, `{"dns":{"nameservers":{"global":`+string(b)+`}}}`, "dns.nameservers.global")

	expectOK(t, `{"dns":{"nameservers":{"split":{"corp.example.com":["10.0.0.53","10.0.0.54"],"lan":["192.168.1.1"]}}}}`)
	expectErr(t, `{"dns":{"nameservers":{"split":{"corp.example.com":[]}}}}`, "dns.nameservers.split.corp.example.com")
	expectErr(t, `{"dns":{"nameservers":{"split":{"corp.example.com":["x"]}}}}`, "dns.nameservers.split.corp.example.com[0]")
	expectErr(t, `{"dns":{"nameservers":{"split":{"bad domain":["10.0.0.1"]}}}}`, "dns.nameservers.split")
	expectOK(t, `{"dns":{"search_domains":["corp.example.com","lan"]}}`)
	expectErr(t, `{"dns":{"search_domains":["corp example"]}}`, "dns.search_domains[0]")
}

func TestValidateExtraRecords(t *testing.T) {
	expectOK(t, `{"dns":{"extra_records":[{"name":"nas.acme.tailnet.internal","type":"A","value":"100.64.0.5"},{"name":"v6.example","type":"aaaa","value":"fd7a:115c:a1e0::5"}]}}`)
	expectErr(t, `{"dns":{"extra_records":[{"name":"x.example","type":"CNAME","value":"y.example"}]}}`, "dns.extra_records[0].type")
	expectErr(t, `{"dns":{"extra_records":[{"name":"x.example","type":"A","value":"fd7a::1"}]}}`, "dns.extra_records[0].value")
	expectErr(t, `{"dns":{"extra_records":[{"name":"x.example","type":"AAAA","value":"100.64.0.1"}]}}`, "dns.extra_records[0].value")
	expectErr(t, `{"dns":{"extra_records":[{"name":"x.example","type":"AAAA","value":"::ffff:100.64.0.1"}]}}`, "dns.extra_records[0].value")
	expectErr(t, `{"dns":{"extra_records":[{"name":"","type":"A","value":"100.64.0.1"}]}}`, "dns.extra_records[0].name")
	rec := func(n int) string {
		xs := make([]ExtraRecord, n)
		for i := range xs {
			xs[i] = ExtraRecord{Name: fmt.Sprintf("h%d.example", i), Type: "A", Value: "100.64.0.1"}
		}
		b, _ := json.Marshal(xs)
		return `{"dns":{"extra_records":` + string(b) + `}}`
	}
	expectOK(t, rec(MaxExtraRecords))
	expectErr(t, rec(MaxExtraRecords+1), "dns.extra_records")
}

func TestValidateOIDC(t *testing.T) {
	on := func(extra string) string {
		return `{"oidc":{"enabled":true,"issuer":"https://id.example.com/realms/x","client_id":"headscale"` + extra + `}}`
	}
	expectOK(t, on(""))
	expectOK(t, on(`,"allowed_domains":["Example.COM"],"allowed_users":["alice@example.com"],"allowed_groups":["/headscale"],"extra_params":{"domain_hint":"example.com"},"pkce":{"method":"plain"}`))
	// 無効なら発行元などは空でよい
	expectOK(t, `{"oidc":{"enabled":false}}`)
	expectErr(t, `{"oidc":{"enabled":true}}`, "oidc.issuer")
	expectErr(t, `{"oidc":{"enabled":true}}`, "oidc.client_id")
	if errs := validate(t, on(""), ValidateOptions{ServerHost: host}); errs["oidc.client_secret"] == "" {
		t.Errorf("シークレットが無いのに有効にできた: %v", errs)
	}
	for _, issuer := range []string{"http://id.example.com", "id.example.com", "https://user:pw@id.example.com", "https://id.example.com/#frag", "https://", "ftp://id.example.com"} {
		expectErr(t, fmt.Sprintf(`{"oidc":{"enabled":true,"issuer":%q,"client_id":"c"}}`, issuer), "oidc.issuer")
	}
	// 開発では http を許す
	if errs := validate(t, `{"oidc":{"enabled":true,"issuer":"http://auth.localhost:8080","client_id":"c"}}`,
		ValidateOptions{ServerHost: host, SecretSet: true, AllowHTTPIssuer: true}); errs != nil {
		t.Errorf("開発の http: %v", errs)
	}
	expectErr(t, on(`,"scope":["profile","email"]`), "oidc.scope")
	expectErr(t, on(`,"scope":["openid","a b"]`), "oidc.scope[1]")
	expectErr(t, on(`,"pkce":{"method":"S512"}`), "oidc.pkce.method")
	expectErr(t, on(`,"allowed_users":["alice"]`), "oidc.allowed_users[0]")
	expectErr(t, on(`,"allowed_domains":["not a domain"]`), "oidc.allowed_domains[0]")
	expectErr(t, on(`,"allowed_groups":[""]`), "oidc.allowed_groups[0]")
	expectErr(t, on(`,"extra_params":{"Domain_Hint":"x"}`), "oidc.extra_params")
	expectErr(t, on(`,"extra_params":{"x":"a\nb"}`), "oidc.extra_params.x")
	expectErr(t, on(`,"client_id":"a\tb"`), "oidc.client_id")
	params := map[string]string{}
	for i := range MaxExtraParams + 1 {
		params[fmt.Sprintf("p%d", i)] = "v"
	}
	b, _ := json.Marshal(params)
	expectErr(t, on(`,"extra_params":`+string(b)), "oidc.extra_params")
	groups := make([]string, MaxAllowedEntries+1)
	for i := range groups {
		groups[i] = "g"
	}
	b, _ = json.Marshal(groups)
	expectErr(t, on(`,"allowed_groups":`+string(b)), "oidc.allowed_groups")
	b, _ = json.Marshal(groups[:MaxAllowedEntries])
	expectOK(t, on(`,"allowed_groups":`+string(b)))
}

func TestValidateNodeAndOthers(t *testing.T) {
	for _, v := range []string{"0", "180d", "720h", "1h30m", "1y2w3d4h5m6s7ms", "90s", "0s"} {
		expectOK(t, fmt.Sprintf(`{"node":{"expiry":%q}}`, v))
	}
	for _, v := range []string{"-1h", "1.5h", "10", "1us", "1d1y", "forever", "999999999999y"} {
		expectErr(t, fmt.Sprintf(`{"node":{"expiry":%q}}`, v), "node.expiry")
	}
	// 65 秒より長くないと Headscale が起動を拒む
	expectErr(t, `{"node":{"ephemeral_inactivity_timeout":"65s"}}`, "node.ephemeral_inactivity_timeout")
	expectOK(t, `{"node":{"ephemeral_inactivity_timeout":"65.001s"}}`)
	expectOK(t, `{"node":{"ephemeral_inactivity_timeout":"66s"}}`)
	expectErr(t, `{"node":{"ephemeral_inactivity_timeout":"300"}}`, "node.ephemeral_inactivity_timeout")
	expectErr(t, `{"node":{"ephemeral_inactivity_timeout":"1d"}}`, "node.ephemeral_inactivity_timeout")
	expectOK(t, `{"prefixes":{"allocation":"Random"}}`)
	expectErr(t, `{"prefixes":{"allocation":"linear"}}`, "prefixes.allocation")

	if d, err := ParseNodeExpiry("1w1d"); err != nil || d != 8*24*time.Hour {
		t.Errorf("ParseNodeExpiry(1w1d) = %v %v", d, err)
	}
}

func TestChangedSections(t *testing.T) {
	a := Defaults("box")
	b := Defaults("box")
	if got := ChangedSections(a, b); got != nil {
		t.Errorf("同じなのに %v", got)
	}
	b.DNS.MagicDNS = false
	b.Taildrop.Enabled = false
	if got := ChangedSections(a, b); !reflect.DeepEqual(got, []string{"dns", "taildrop"}) {
		t.Errorf("ChangedSections = %v", got)
	}
}

func TestUserConfig(t *testing.T) {
	s, secret := mustParse(t, `{"dns":{"extra_records":[{"name":"nas.box.tailnet.internal","type":"A","value":"100.64.0.5"}],
		"nameservers":{"split":{"corp.example.com":["10.0.0.53"]}}},
		"oidc":{"enabled":true,"issuer":"https://id.example.com","client_id":"cid","client_secret":"s3cr3t","extra_params":{"domain_hint":"example.com"}},
		"node":{"expiry":"180d"}}`)
	uc := s.UserConfig(*secret)
	b, err := json.Marshal(uc)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"dns":{"base_domain":"box.tailnet.internal","extra_records":[{"name":"nas.box.tailnet.internal","type":"A","value":"100.64.0.5"}],` +
		`"magic_dns":true,"nameservers":{"global":["1.1.1.1"],"split":{"corp.example.com":["10.0.0.53"]}},"override_local_dns":false,"search_domains":[]},` +
		`"node":{"ephemeral":{"inactivity_timeout":"30m"},"expiry":"180d"},` +
		`"oidc":{"allowed_domains":[],"allowed_groups":[],"allowed_users":[],"client_id":"cid","client_secret":"s3cr3t",` +
		`"email_verified_required":true,"extra_params":{"domain_hint":"example.com"},"issuer":"https://id.example.com",` +
		`"pkce":{"enabled":true,"method":"S256"},"scope":["openid","profile","email"],"use_expiry_from_token":false},` +
		`"prefixes":{"allocation":"sequential"},"taildrop":{"enabled":true}}`
	if string(b) != want {
		t.Fatalf("user_config が違う\n got %s\nwant %s", b, want)
	}
	// OIDC が無効なら oidc を書かない（Headscale は oidc.issuer があるときだけ OIDC を使う）
	s.OIDC.Enabled = false
	if _, ok := s.UserConfig("s3cr3t")["oidc"]; ok {
		t.Error("無効な OIDC を書いた")
	}
	// settings にない運営のキーは入れない
	for _, k := range []string{"server_url", "listen_addr", "policy", "derp", "database", "tls_cert_path"} {
		if _, ok := uc[k]; ok {
			t.Errorf("user_config に %s がある", k)
		}
	}
}

// 大文字小文字や末尾の . だけが違う split のドメインは、どちらかを黙って残さず誤りにする
func TestSplitDuplicateDomains(t *testing.T) {
	for range 20 { // 地図の順は実行ごとに変わるので、何度か回しても結果が同じこと
		expectErr(t, `{"dns":{"nameservers":{"split":{"Corp.example.com":["10.0.0.1"],"corp.example.com.":["10.0.0.2"]}}}}`, "dns.nameservers.split")
	}
	expectOK(t, `{"dns":{"nameservers":{"split":{"a.example.com":["10.0.0.1"],"b.example.com":["10.0.0.2"]}}}}`)
}
