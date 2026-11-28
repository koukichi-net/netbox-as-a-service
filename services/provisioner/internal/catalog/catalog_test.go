package catalog

import (
	"regexp"
	"strings"
	"testing"
)

// リポジトリのカタログ（plugins/catalog.yaml）が形式どおりであること
func TestRepositoryCatalog(t *testing.T) {
	c, err := Load("../../../../plugins/catalog.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Plugins) == 0 {
		t.Fatal("catalog is empty")
	}
	pinned := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*==[0-9][A-Za-z0-9.+!_-]*$`)
	for _, p := range c.Plugins {
		if p.Name == "" || p.Summary == "" {
			t.Errorf("%s: name and summary are required", p.Key)
		}
		if !pinned.MatchString(p.Package) {
			t.Errorf("%s: package must be pinned with ==: %q", p.Key, p.Package)
		}
		if !strings.HasPrefix(p.Homepage, "https://") {
			t.Errorf("%s: homepage must be https: %q", p.Key, p.Homepage)
		}
		if _, ok := c.Get(p.Key); !ok {
			t.Errorf("%s: Get failed", p.Key)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for name, src := range map[string]string{
		"bad key":   "plugins:\n  - key: Bad-Key\n",
		"duplicate": "plugins:\n  - key: a\n  - key: a\n",
		"not yaml":  "plugins: [",
	} {
		if _, err := Parse([]byte(src)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	c, err := Parse([]byte("plugins:\n  - key: netbox_dns\n    config: {a: {b: 1}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := c.Get("netbox_dns")
	if _, ok := p.Config["a"].(map[string]any); !ok {
		t.Errorf("nested config not decoded as map[string]any: %T", p.Config["a"])
	}
}
