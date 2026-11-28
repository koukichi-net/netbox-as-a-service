package catalog

import (
	"strings"
	"testing"
)

func TestLoadTestdata(t *testing.T) {
	c, err := Load("../../testdata/catalog.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ps := c.Plugins()
	if len(ps) != 4 {
		t.Fatalf("len = %d", len(ps))
	}
	if ps[0].Key != "netbox_topology_views" || ps[0].Version != "4.2.1" || ps[0].Name != "Topology Views" {
		t.Errorf("1 件目が違う: %+v", ps[0])
	}
	if ps[0].Config["static_image_directory"] != "netbox_topology_views/img" {
		t.Errorf("config が読めていない: %+v", ps[0].Config)
	}
	var p Plugin
	for _, x := range ps {
		if x.Key == "netbox_unpinned" {
			p = x
		}
	}
	if p.Key == "" || p.Version != "" || p.Name != "netbox_unpinned" {
		t.Errorf("版を固定しない例: %+v", p)
	}
	if !c.Has("netbox_bgp") || c.Has("netbox_nope") {
		t.Error("Has が正しくない")
	}
	// 返した一覧を書き換えても中身は変わらない
	ps[0].Key = "x"
	if !c.Has("netbox_topology_views") || c.Plugins()[0].Key != "netbox_topology_views" {
		t.Error("内部の一覧が書き換わった")
	}
}

func TestVersionOf(t *testing.T) {
	cases := map[string]string{
		"netbox-bgp==0.15.0":                         "0.15.0",
		"netbox-bgp == 0.15.0":                       "0.15.0",
		"netbox-bgp==0.15.0; python_version>='3.10'": "0.15.0",
		"netbox-bgp>=0.15":                           "",
		"netbox-bgp":                                 "",
		"netbox-bgp==4.0.0b1":                        "4.0.0b1",
	}
	for in, want := range cases {
		if got := VersionOf(in); got != want {
			t.Errorf("VersionOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"重複": `plugins:
  - {key: a_b, package: a==1}
  - {key: a_b, package: b==1}`,
		"key の形式": `plugins:
  - {key: a-b, package: a==1}`,
		"package なし": `plugins:
  - {key: a_b}`,
		"YAML の誤り": `plugins: [`,
	}
	for name, src := range cases {
		if _, err := Parse([]byte(src)); err == nil {
			t.Errorf("%s: エラーにならない", name)
		}
	}
}

func TestParseUnknownFieldsIgnored(t *testing.T) {
	c, err := Parse([]byte("plugins:\n  - {key: a_b, package: a==1, min_netbox: '4.2'}\nextra: 1\n"))
	if err != nil || !c.Has("a_b") {
		t.Fatalf("未知の項目で失敗した: %v", err)
	}
}

func TestParseEmpty(t *testing.T) {
	c, err := Parse([]byte("plugins: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Plugins()) != 0 {
		t.Error("空でない")
	}
	if _, err := Load("no-such-file.yaml"); err == nil || !strings.Contains(err.Error(), "読めません") {
		t.Errorf("存在しないファイル: %v", err)
	}
}
