package config

import (
	"strings"
	"testing"
)

func siteEnv(over map[string]string) func(string) string {
	env := map[string]string{
		"PUBLIC_URL":           "https://iikanzi.com",
		"USER_PORTAL_URL":      "https://naas.iikanzi.com",
		"HAAS_USER_PORTAL_URL": "https://haas.iikanzi.com/",
		"ID_URL":               "https://id.iikanzi.com",
		"SUPPORT_EMAIL":        "abuse@koukichi.net",
	}
	for k, v := range over {
		env[k] = v
	}
	return func(k string) string { return env[k] }
}

func TestLoadSite(t *testing.T) {
	c, err := LoadSiteFrom(siteEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != ":8080" || c.PublicURL != "https://iikanzi.com" || !c.Secure {
		t.Errorf("config = %+v", c)
	}
	// 末尾の / は外す
	if c.NaaSURL != "https://naas.iikanzi.com" || c.HaaSURL != "https://haas.iikanzi.com" || c.IDURL != "https://id.iikanzi.com" {
		t.Errorf("links = %q %q %q", c.NaaSURL, c.HaaSURL, c.IDURL)
	}
	if c.AccountURL() != "https://id.iikanzi.com/account" {
		t.Errorf("AccountURL = %q", c.AccountURL())
	}
	if c.SupportEmail != "abuse@koukichi.net" {
		t.Errorf("SupportEmail = %q", c.SupportEmail)
	}

	// 開発（PUBLIC_URL が http）は http のリンクを許す。HSTS は付けない
	c, err = LoadSiteFrom(siteEnv(map[string]string{
		"PUBLIC_URL": "http://localhost:8080", "USER_PORTAL_URL": "http://naas.localhost:8080",
		"HAAS_USER_PORTAL_URL": "http://haas.localhost:8080", "ID_URL": "http://id.localhost:8080", "SUPPORT_EMAIL": "",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Secure || c.NaaSURL != "http://naas.localhost:8080" || c.SupportEmail != "" {
		t.Errorf("dev config = %+v", c)
	}
}

func TestLoadSiteRejects(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"missing", map[string]string{"USER_PORTAL_URL": "", "ID_URL": " "}, "USER_PORTAL_URL, ID_URL"},
		{"relative", map[string]string{"USER_PORTAL_URL": "/naas"}, "USER_PORTAL_URL は http(s)://"},
		{"no host", map[string]string{"ID_URL": "https://"}, "ID_URL は http(s)://"},
		{"scheme", map[string]string{"HAAS_USER_PORTAL_URL": "javascript:alert(1)"}, "HAAS_USER_PORTAL_URL は http(s)://"},
		{"ftp", map[string]string{"HAAS_USER_PORTAL_URL": "ftp://haas.iikanzi.com"}, "HAAS_USER_PORTAL_URL は http(s)://"},
		{"userinfo", map[string]string{"USER_PORTAL_URL": "https://a@evil.example"}, "USER_PORTAL_URL には利用者名"},
		{"query", map[string]string{"USER_PORTAL_URL": "https://naas.iikanzi.com?x=1"}, "USER_PORTAL_URL には利用者名"},
		{"fragment", map[string]string{"ID_URL": "https://id.iikanzi.com#x"}, "ID_URL には利用者名"},
		{"path", map[string]string{"ID_URL": "https://id.iikanzi.com/account"}, "ID_URL にはパス"},
		{"public path", map[string]string{"PUBLIC_URL": "https://iikanzi.com/x"}, "PUBLIC_URL にはパス"},
		// 本番（PUBLIC_URL が https）は http のリンクを許さない
		{"http in prod", map[string]string{"HAAS_USER_PORTAL_URL": "http://haas.iikanzi.com"}, "HAAS_USER_PORTAL_URL も https"},
		{"email", map[string]string{"SUPPORT_EMAIL": "a b@example.com"}, "SUPPORT_EMAIL"},
		{"email no at", map[string]string{"SUPPORT_EMAIL": "support"}, "SUPPORT_EMAIL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadSiteFrom(siteEnv(tc.env))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}
