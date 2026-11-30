package render

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/validate"
)

// testURLs は見本の URL のホストを許すポリシー。
var testURLs = func() *validate.URLPolicy {
	hosts, err := validate.ParseHostPatterns("naas.example.com,naas.example.com:8443,*.naas.example.com,id.example.com," +
		"haas.example.com,*.haas.example.com")
	if err != nil {
		panic(err)
	}
	return &validate.URLPolicy{Hosts: hosts}
}()

// SampleData は各テンプレートの見本の data。結合テストでも同じ値を使う。
func sampleData() map[string]map[string]any {
	return map[string]map[string]any{
		"verify_email":   {"name": "山田 太郎", "verify_url": "https://naas.example.com/verify?token=abc&x=1"},
		"password_reset": {"name": "山田 太郎", "reset_url": "https://naas.example.com/reset?token=def"},
		"account_exists": {"login_url": "https://id.example.com/login", "reset_url": "https://id.example.com/forgot", "brand_name": "iikanzi ID"},
		"passkey_changed": {
			"name": "山田 太郎", "action": "added", "passkey_name": "家の iPhone",
			"account_url": "https://id.example.com/account", "brand_name": "iikanzi ID",
		},
		"request_received":  {"name": "山田 太郎", "netbox_id": "lab-01", "fqdn": "lab-01.naas.example.com"},
		"admin_new_request": {"netbox_id": "lab-01", "requester_email": "taro@example.com", "admin_url": "https://naas.example.com:8443/instances/01J"},
		"request_rejected":  {"name": "山田 太郎", "netbox_id": "lab-01", "reason": "用途を教えてください。\n再申請をお待ちしています。"},
		"instance_ready": {
			"name": "山田 太郎", "netbox_id": "lab-01", "url": "https://lab-01.naas.example.com",
			"admin_username": "admin", "admin_password": "Xy7-pQ2r-Lm9s",
		},
		"instance_deleted": {"name": "山田 太郎", "netbox_id": "lab-01"},
		"instance_expiring": {
			"name": "山田 太郎", "netbox_id": "lab-01", "url": "https://lab-01.naas.example.com",
			"expires_at": "2027年1月27日", "days_left": float64(10), "portal_url": "https://naas.example.com/instances/01J",
		},
		"instance_extended": {"name": "山田 太郎", "netbox_id": "lab-01", "expires_at": "2027年2月26日"},
		"instance_expired":  {"name": "山田 太郎", "netbox_id": "lab-01"},

		"haas_request_received":  {"name": "山田 太郎", "headscale_id": "acme-vpn", "fqdn": "acme-vpn.haas.example.com"},
		"haas_admin_new_request": {"headscale_id": "acme-vpn", "requester_email": "taro@example.com", "admin_url": "https://naas.example.com:8443/haas/instances/01J"},
		"haas_request_rejected":  {"name": "山田 太郎", "headscale_id": "acme-vpn", "reason": "用途を教えてください。\n再申請をお待ちしています。"},
		"haas_instance_ready":    {"name": "山田 太郎", "headscale_id": "acme-vpn", "url": "https://acme-vpn.haas.example.com"},
		"haas_instance_deleted":  {"name": "山田 太郎", "headscale_id": "acme-vpn"},
		"haas_instance_expiring": {
			"name": "山田 太郎", "headscale_id": "acme-vpn", "url": "https://acme-vpn.haas.example.com",
			"expires_at": "2027年1月27日", "days_left": float64(10), "portal_url": "https://haas.example.com/instances/01J",
		},
		"haas_instance_extended": {"name": "山田 太郎", "headscale_id": "acme-vpn", "expires_at": "2027年2月26日"},
		"haas_instance_expired":  {"name": "山田 太郎", "headscale_id": "acme-vpn"},
	}
}

func TestAllTemplatesRender(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	samples := sampleData()
	if len(samples) != len(Specs) || len(Specs) != 20 {
		t.Fatalf("テンプレートは 20 種（NaaS と auth の 12 種、HaaS の 8 種）のはず: specs=%d samples=%d", len(Specs), len(samples))
	}
	dump := os.Getenv("RENDER_DUMP_DIR") // 目視の確認用に書き出す
	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			data, errs := Validate(name, samples[name], testURLs)
			if errs != nil {
				t.Fatalf("検査で弾かれた: %v", errs)
			}
			out, err := r.Render(name, data)
			if err != nil {
				t.Fatal(err)
			}
			if out.Subject == "" || strings.ContainsAny(out.Subject, "\r\n") {
				t.Fatalf("件名が不正: %q", out.Subject)
			}
			for k, v := range data {
				if k == "action" {
					continue
				}
				if k == "reason" {
					for _, line := range strings.Split(v, "\n") {
						if !strings.Contains(out.Text, line) || !strings.Contains(out.HTML, line) {
							t.Errorf("reason の行 %q が本文にない", line)
						}
					}
					continue
				}
				if !strings.Contains(out.Text, v) {
					t.Errorf("text に %s=%q がない", k, v)
				}
				// HTML では & が &amp; になる
				if !strings.Contains(out.HTML, strings.ReplaceAll(v, "&", "&amp;")) {
					t.Errorf("html に %s=%q がない", k, v)
				}
			}
			if !strings.HasPrefix(out.HTML, "<!DOCTYPE html>") || !strings.Contains(out.HTML, "max-width:600px") {
				t.Error("HTML の外枠がない")
			}
			if !strings.Contains(out.HTML, "<title>"+out.Subject+"</title>") {
				t.Error("title に件名がない")
			}
			const sendOnly = "このメールは送信専用です。返信いただいてもお答えできません。"
			if !strings.Contains(out.Text, sendOnly) || !strings.Contains(out.HTML, sendOnly) {
				t.Error("送信専用の断り書きがない")
			}
			for _, bad := range []string{"<img", "<script", "<style", "gradient", "<no value>"} {
				if strings.Contains(out.HTML, bad) || strings.Contains(out.Text, bad) {
					t.Errorf("本文に %q が含まれている", bad)
				}
			}
			if strings.HasPrefix(out.Text, "\n") || !strings.HasSuffix(out.Text, "\n") {
				t.Error("text の前後の改行が整っていない")
			}
			if dump != "" {
				_ = os.WriteFile(filepath.Join(dump, name+".txt"), []byte("Subject: "+out.Subject+"\n\n"+out.Text), 0o644)
				_ = os.WriteFile(filepath.Join(dump, name+".html"), []byte(out.HTML), 0o644)
			}
		})
	}
}

func TestInstanceReadyGuidesPasswordChange(t *testing.T) {
	r, _ := New()
	data, _ := Validate("instance_ready", sampleData()["instance_ready"], testURLs)
	out, err := r.Render("instance_ready", data)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"初期パスワード", "ユーザー名", "パスワードを変更してください"} {
		if !strings.Contains(out.Text, s) || !strings.Contains(out.HTML, s) {
			t.Errorf("%q がない", s)
		}
	}
}

func render1(t *testing.T, name string, d map[string]any) Rendered {
	t.Helper()
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	data, errs := Validate(name, d, testURLs)
	if errs != nil {
		t.Fatalf("検査で弾かれた: %v", errs)
	}
	out, err := r.Render(name, data)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func bothContain(t *testing.T, out Rendered, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if !strings.Contains(out.Text, s) || !strings.Contains(out.HTML, s) {
			t.Errorf("%q がない\n%s", s, out.Text)
		}
	}
}

// 有効期限の案内は、日数が 3 つともそろったときだけ出す
func TestInstanceReadyExpiryNotice(t *testing.T) {
	d := sampleData()["instance_ready"]
	d["ttl_days"], d["extend_days"], d["extend_window_days"] = float64(60), float64(30), float64(10)
	out := render1(t, "instance_ready", d)
	bothContain(t, out, "有効期限は、使えるようになってから 60 日です", "期限の 10 日前から", "30 日ずつ延長できます")
	if strings.Contains(out.Text, "削除してください。\n\n\n") || !strings.Contains(out.Text, "削除してください。\n\nこの NetBox の有効期限") {
		t.Errorf("案内の前後の空行が崩れている\n%s", out.Text)
	}
	for name, mutate := range map[string]func(map[string]any){
		"なし":   func(d map[string]any) {},
		"一部だけ": func(d map[string]any) { d["ttl_days"] = float64(60) },
	} {
		d := sampleData()["instance_ready"]
		mutate(d)
		out := render1(t, "instance_ready", d)
		if strings.Contains(out.Text, "有効期限") || strings.Contains(out.HTML, "有効期限") {
			t.Errorf("%s: 案内が出てしまう\n%s", name, out.Text)
		}
		if !strings.Contains(out.Text, "削除してください。\n\n--") {
			t.Errorf("%s: 末尾の空行が崩れている\n%s", name, out.Text)
		}
	}
}

func TestInstanceExpiring(t *testing.T) {
	out := render1(t, "instance_expiring", sampleData()["instance_expiring"])
	if out.Subject != "NetBox の有効期限が近づいています（lab-01）" {
		t.Errorf("件名: %q", out.Subject)
	}
	bothContain(t, out, "2027年1月27日（残り 10 日）", "ポータルから延長", "今の有効期限に 30 日が加わります", "元に戻せません",
		"https://naas.example.com/instances/01J", "https://lab-01.naas.example.com")
	// 延長の日数は data で変えられる
	d := sampleData()["instance_expiring"]
	d["extend_days"] = float64(15)
	bothContain(t, render1(t, "instance_expiring", d), "今の有効期限に 15 日が加わります")
	// 数字だけの文字列や json.Number も受け付ける
	for _, v := range []any{"3", json.Number("3")} {
		d := sampleData()["instance_expiring"]
		d["days_left"] = v
		bothContain(t, render1(t, "instance_expiring", d), "（残り 3 日）")
	}
}

func TestInstanceExtendedAndExpired(t *testing.T) {
	out := render1(t, "instance_extended", sampleData()["instance_extended"])
	if out.Subject != "NetBox の有効期限を延長しました（lab-01）" {
		t.Errorf("件名: %q", out.Subject)
	}
	bothContain(t, out, "新しい有効期限", "2027年2月26日")
	out = render1(t, "instance_expired", sampleData()["instance_expired"])
	if out.Subject != "有効期限が切れた NetBox を削除しました（lab-01）" {
		t.Errorf("件名: %q", out.Subject)
	}
	bothContain(t, out, "有効期限が切れたため、削除しました", "データも、すべて削除")
}

func TestHTMLEscaping(t *testing.T) {
	r, _ := New()
	d := sampleData()["request_rejected"]
	d["name"] = `<script>alert("x")</script>`
	d["reason"] = "<b>太字</b>\n2 行目"
	data, errs := Validate("request_rejected", d, testURLs)
	if errs != nil {
		t.Fatal(errs)
	}
	out, err := r.Render("request_rejected", data)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.HTML, "<script>") || strings.Contains(out.HTML, "<b>太字") {
		t.Fatal("HTML がエスケープされていない")
	}
	if !strings.Contains(out.HTML, "&lt;b&gt;太字&lt;/b&gt;<br>") {
		t.Fatalf("reason の改行が <br> になっていない:\n%s", out.HTML)
	}
}

func TestRejectedReasonMayBeEmpty(t *testing.T) {
	r, _ := New()
	d := sampleData()["request_rejected"]
	d["reason"] = ""
	data, errs := Validate("request_rejected", d, testURLs)
	if errs != nil {
		t.Fatal(errs)
	}
	out, err := r.Render("request_rejected", data)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Text, "（記載なし）") {
		t.Fatal("空の理由の表示がない")
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name     string
		template string
		mutate   func(map[string]any)
		field    string
	}{
		{"未知のテンプレート", "nope", func(map[string]any) {}, "template"},
		{"項目の欠落", "verify_email", func(d map[string]any) { delete(d, "verify_url") }, "data.verify_url"},
		{"空文字", "instance_ready", func(d map[string]any) { d["admin_password"] = "  " }, "data.admin_password"},
		{"文字列以外", "instance_deleted", func(d map[string]any) { d["netbox_id"] = 12 }, "data.netbox_id"},
		{"null", "instance_deleted", func(d map[string]any) { d["name"] = nil }, "data.name"},
		{"件名に入る値の改行", "instance_ready", func(d map[string]any) { d["netbox_id"] = "a\r\nBcc: x@example.com" }, "data.netbox_id"},
		{"LF だけの改行", "request_received", func(d map[string]any) { d["name"] = "a\nb" }, "data.name"},
		{"Unicode の行区切り", "request_received", func(d map[string]any) { d["fqdn"] = "a\u2028b" }, "data.fqdn"},
		{"javascript の URL", "verify_email", func(d map[string]any) { d["verify_url"] = "javascript:alert(1)" }, "data.verify_url"},
		{"相対 URL", "password_reset", func(d map[string]any) { d["reset_url"] = "/reset?token=x" }, "data.reset_url"},
		{"メールアドレスでない", "admin_new_request", func(d map[string]any) { d["requester_email"] = "nobody" }, "data.requester_email"},
		{"長すぎる", "instance_deleted", func(d map[string]any) { d["name"] = strings.Repeat("あ", 501) }, "data.name"},
		{"許可されていないホスト", "verify_email", func(d map[string]any) { d["verify_url"] = "https://evil.example.org/verify" }, "data.verify_url"},
		{"許可されていないポート", "admin_new_request", func(d map[string]any) { d["admin_url"] = "https://naas.example.com:9443/" }, "data.admin_url"},
		{"表示名付きのアドレス", "admin_new_request", func(d map[string]any) { d["requester_email"] = "Evil <a@example.com>" }, "data.requester_email"},
		{"複数のアドレス", "admin_new_request", func(d map[string]any) { d["requester_email"] = "a@example.com,b@example.com" }, "data.requester_email"},
		{"action が未知", "passkey_changed", func(d map[string]any) { d["action"] = "renamed" }, "data.action"},
		{"action の欠落", "passkey_changed", func(d map[string]any) { delete(d, "action") }, "data.action"},
		{"passkey_name の欠落", "passkey_changed", func(d map[string]any) { d["passkey_name"] = "" }, "data.passkey_name"},
		{"account_url のホスト", "passkey_changed", func(d map[string]any) { d["account_url"] = "https://evil.example.org/" }, "data.account_url"},
		{"brand_name の改行", "verify_email", func(d map[string]any) { d["brand_name"] = "a\nb" }, "data.brand_name"},
		{"brand_name が長すぎる", "password_reset", func(d map[string]any) { d["brand_name"] = strings.Repeat("a", 101) }, "data.brand_name"},
		{"brand_name が文字列でない", "passkey_changed", func(d map[string]any) { d["brand_name"] = 1 }, "data.brand_name"},
		{"days_left の欠落", "instance_expiring", func(d map[string]any) { delete(d, "days_left") }, "data.days_left"},
		{"days_left が負", "instance_expiring", func(d map[string]any) { d["days_left"] = float64(-1) }, "data.days_left"},
		{"days_left が小数", "instance_expiring", func(d map[string]any) { d["days_left"] = 1.5 }, "data.days_left"},
		{"days_left が数字でない", "instance_expiring", func(d map[string]any) { d["days_left"] = "10日" }, "data.days_left"},
		{"days_left が真偽値", "instance_expiring", func(d map[string]any) { d["days_left"] = true }, "data.days_left"},
		{"days_left が大きすぎる", "instance_expiring", func(d map[string]any) { d["days_left"] = float64(100000) }, "data.days_left"},
		{"extend_days が 0", "instance_expiring", func(d map[string]any) { d["extend_days"] = float64(0) }, "data.extend_days"},
		{"portal_url のホスト", "instance_expiring", func(d map[string]any) { d["portal_url"] = "https://evil.example.org/" }, "data.portal_url"},
		{"url のホスト", "instance_expiring", func(d map[string]any) { d["url"] = "https://evil.example.org/" }, "data.url"},
		{"expires_at の改行", "instance_extended", func(d map[string]any) { d["expires_at"] = "2027年\n2月" }, "data.expires_at"},
		{"expires_at の欠落", "instance_extended", func(d map[string]any) { delete(d, "expires_at") }, "data.expires_at"},
		{"ttl_days が文字列", "instance_ready", func(d map[string]any) { d["ttl_days"] = "六十" }, "data.ttl_days"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := map[string]any{}
			if s, ok := sampleData()[c.template]; ok {
				d = s
			}
			c.mutate(d)
			_, errs := Validate(c.template, d, testURLs)
			if _, ok := errs[c.field]; !ok {
				t.Fatalf("%s が弾かれていない: %v", c.field, errs)
			}
		})
	}
}

func TestValidateDropsUnknownFields(t *testing.T) {
	d := sampleData()["instance_deleted"]
	d["extra"] = "x"
	data, errs := Validate("instance_deleted", d, testURLs)
	if errs != nil {
		t.Fatal(errs)
	}
	if _, ok := data["extra"]; ok {
		t.Fatal("未知の項目は保存しない")
	}
}

func TestMultilineNormalized(t *testing.T) {
	d := sampleData()["request_rejected"]
	d["reason"] = "1 行目\r\n2 行目\r3 行目"
	data, errs := Validate("request_rejected", d, testURLs)
	if errs != nil {
		t.Fatal(errs)
	}
	if data["reason"] != "1 行目\n2 行目\n3 行目" {
		t.Fatalf("改行がそろっていない: %q", data["reason"])
	}
}

func TestBrandName(t *testing.T) {
	r, _ := New()
	for _, name := range []string{"verify_email", "password_reset", "passkey_changed", "account_exists"} {
		// 指定すれば本文と外枠に出る
		data, errs := Validate(name, sampleData()[name], testURLs)
		if errs != nil {
			t.Fatal(errs)
		}
		data["brand_name"] = "iikanzi ID"
		out, err := r.Render(name, data)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.Text, "iikanzi ID") || strings.Contains(out.Text, DefaultBrand) {
			t.Errorf("%s: text のサービス名\n%s", name, out.Text)
		}
		if strings.Count(out.HTML, "iikanzi ID") < 3 || strings.Contains(out.HTML, DefaultBrand) {
			t.Errorf("%s: HTML のサービス名（本文と外枠の上下）\n%s", name, out.HTML)
		}
		// 省略すれば既定の名前
		d := sampleData()[name]
		delete(d, "brand_name")
		data, errs = Validate(name, d, testURLs)
		if errs != nil {
			t.Fatal(errs)
		}
		if data["brand_name"] != DefaultBrand {
			t.Fatalf("%s: 既定の名前にならない: %q", name, data["brand_name"])
		}
		out, err = r.Render(name, data)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.Text, DefaultBrand) || strings.Count(out.HTML, DefaultBrand) < 3 {
			t.Errorf("%s: 既定の名前が出ていない", name)
		}
	}
	// brand_name を受け付けないテンプレートでは捨て、外枠は既定の名前のまま
	d := sampleData()["instance_deleted"]
	d["brand_name"] = "iikanzi ID"
	data, errs := Validate("instance_deleted", d, testURLs)
	if errs != nil {
		t.Fatal(errs)
	}
	out, err := r.Render("instance_deleted", data)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.HTML, "iikanzi ID") || !strings.Contains(out.HTML, DefaultBrand) {
		t.Error("instance_deleted のサービス名は変えられない")
	}
}

func TestProductOf(t *testing.T) {
	for name, want := range map[string]Product{
		"instance_ready": ProductNaaS, "verify_email": ProductNaaS, "haas_instance_ready": ProductHaaS, "haas_admin_new_request": ProductHaaS,
	} {
		if got := ProductOf(name); got != want {
			t.Errorf("%s: %q", name, got)
		}
	}
	if BrandOf("instance_ready") != DefaultBrand || BrandOf("haas_instance_ready") != HaaSBrand {
		t.Fatal("BrandOf")
	}
}

// HaaS のテンプレートは、件名・本文・外枠のどこにも NetBox を出さず、サービス名は Headscale as a Service にする
func TestHaaSTemplatesBrand(t *testing.T) {
	r, _ := New()
	n := 0
	for _, name := range Names() {
		if ProductOf(name) != ProductHaaS {
			continue
		}
		n++
		// NaaS の同名のテンプレートがあり、項目は netbox_id を headscale_id にして admin_* を除いたもの
		naas := strings.TrimPrefix(name, HaaSPrefix)
		var want []string
		for _, f := range Specs[naas] {
			switch f.Name {
			case "admin_username", "admin_password":
				continue
			case "netbox_id":
				want = append(want, "headscale_id")
			default:
				want = append(want, f.Name)
			}
		}
		var got []string
		for _, f := range Specs[name] {
			got = append(got, f.Name)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s の項目: %v（期待 %v）", name, got, want)
		}
		data, errs := Validate(name, sampleData()[name], testURLs)
		if errs != nil {
			t.Fatalf("%s: %v", name, errs)
		}
		out, err := r.Render(name, data)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"NetBox", "netbox", DefaultBrand, "パスワード"} {
			if strings.Contains(out.Subject+out.Text+out.HTML, bad) {
				t.Errorf("%s に %q が含まれている", name, bad)
			}
		}
		if !strings.Contains(out.Subject, "Headscale") {
			t.Errorf("%s の件名: %q", name, out.Subject)
		}
		if !strings.Contains(out.Text, HaaSBrand) || strings.Count(out.HTML, HaaSBrand) < 2 {
			t.Errorf("%s: サービス名（text の署名、HTML の外枠の上下）", name)
		}
	}
	if n != 8 {
		t.Fatalf("HaaS のテンプレートは 8 種のはず: %d", n)
	}
}

func TestHaaSInstanceReady(t *testing.T) {
	r, _ := New()
	d := sampleData()["haas_instance_ready"]
	data, _ := Validate("haas_instance_ready", d, testURLs)
	out, err := r.Render("haas_instance_ready", data)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"ユーザーと認証キー", "tailscale up --login-server https://acme-vpn.haas.example.com --authkey"} {
		if !strings.Contains(out.Text, s) || !strings.Contains(out.HTML, s) {
			t.Errorf("%q がない", s)
		}
	}
	if strings.Contains(out.Text, "有効期限") {
		t.Error("日数が無いのに有効期限の案内が出ている")
	}
	// 日数が 3 つそろうと有効期限の案内が出る
	d["ttl_days"], d["extend_days"], d["extend_window_days"] = 60, 30, 10
	data, _ = Validate("haas_instance_ready", d, testURLs)
	out, err = r.Render("haas_instance_ready", data)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"使えるようになってから 60 日", "期限の 10 日前から", "30 日ずつ延長"} {
		if !strings.Contains(out.Text, s) || !strings.Contains(out.HTML, s) {
			t.Errorf("%q がない", s)
		}
	}
	// HaaS のホストでない URL は通さない（ALLOWED_URL_HOSTS）
	d["url"] = "https://evil.example.org"
	if _, errs := Validate("haas_instance_ready", d, testURLs); errs["data.url"] == "" {
		t.Error("許可していないホストが通った")
	}
}

func TestPasskeyChanged(t *testing.T) {
	r, _ := New()
	for _, c := range []struct{ action, subject, verb, advice string }{
		{"added", "パスキーが追加されました", "追加されました", "見覚えのないパスキーを削除してください"},
		{"removed", "パスキーが削除されました", "削除されました", "登録されているパスキーを確認してください"},
	} {
		d := sampleData()["passkey_changed"]
		d["action"] = c.action
		data, errs := Validate("passkey_changed", d, testURLs)
		if errs != nil {
			t.Fatal(errs)
		}
		out, err := r.Render("passkey_changed", data)
		if err != nil {
			t.Fatal(err)
		}
		if out.Subject != c.subject {
			t.Errorf("件名: %q", out.Subject)
		}
		for _, s := range []string{c.verb, c.advice, "家の iPhone", "パスワードを変更", "https://id.example.com/account"} {
			if !strings.Contains(out.Text, s) || !strings.Contains(out.HTML, s) {
				t.Errorf("%s: %q がない", c.action, s)
			}
		}
	}
	// account_url は省略できる
	d := sampleData()["passkey_changed"]
	delete(d, "account_url")
	data, errs := Validate("passkey_changed", d, testURLs)
	if errs != nil {
		t.Fatal(errs)
	}
	out, err := r.Render("passkey_changed", data)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.Text, "アカウント：") || strings.Contains(out.HTML, "<a ") {
		t.Errorf("account_url がないのにリンクがある\n%s", out.Text)
	}
	// パスキーの名前は HTML でエスケープする
	d = sampleData()["passkey_changed"]
	d["passkey_name"] = `<a href="https://evil.example.org">x</a>`
	data, errs = Validate("passkey_changed", d, testURLs)
	if errs != nil {
		t.Fatal(errs)
	}
	out, err = r.Render("passkey_changed", data)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.HTML, `<a href="https://evil.example.org">`) {
		t.Error("パスキーの名前がエスケープされていない")
	}
}

func TestValidateEmailNormalized(t *testing.T) {
	d := sampleData()["admin_new_request"]
	d["requester_email"] = "Taro@Example.COM"
	data, errs := Validate("admin_new_request", d, testURLs)
	if errs != nil {
		t.Fatal(errs)
	}
	if data["requester_email"] != "taro@example.com" {
		t.Fatalf("小文字にそろえる: %q", data["requester_email"])
	}
}

func TestValidateWithoutPolicyRejectsURLs(t *testing.T) {
	if _, errs := Validate("verify_email", sampleData()["verify_email"], nil); errs["data.verify_url"] == "" {
		t.Fatal("ポリシーがなければ URL は通さない")
	}
}
