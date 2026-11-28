// Package catalog はプラグイン一覧（PLUGIN_CATALOG_FILE の YAML）を読む。
package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Plugin struct {
	Key      string         `yaml:"key"`
	Name     string         `yaml:"name"`
	Package  string         `yaml:"package"`
	Summary  string         `yaml:"summary"`
	Homepage string         `yaml:"homepage"`
	Config   map[string]any `yaml:"config"`
	// Version は Package の "==" 以降（固定していなければ空）
	Version string `yaml:"-"`
}

type Catalog struct {
	plugins []Plugin
	byKey   map[string]int
}

type file struct {
	Plugins []Plugin `yaml:"plugins"`
}

// key は Python のモジュール名
var keyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func Load(path string) (*Catalog, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("プラグイン一覧を読めません: %w", err)
	}
	c, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func Parse(b []byte) (*Catalog, error) {
	var f file
	// provisioner 側が項目を足しても起動できるよう、未知の項目は無視する
	if err := yaml.NewDecoder(bytes.NewReader(b)).Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("YAML を解釈できません: %w", err)
	}
	c := &Catalog{byKey: map[string]int{}}
	var errs []error
	for i, p := range f.Plugins {
		p.Key = strings.TrimSpace(p.Key)
		p.Package = strings.TrimSpace(p.Package)
		if !keyPattern.MatchString(p.Key) {
			errs = append(errs, fmt.Errorf("plugins[%d]: key %q は Python のモジュール名ではありません", i, p.Key))
			continue
		}
		if _, dup := c.byKey[p.Key]; dup {
			errs = append(errs, fmt.Errorf("plugins[%d]: key %q が重複しています", i, p.Key))
			continue
		}
		if p.Package == "" {
			errs = append(errs, fmt.Errorf("plugins[%d]: package がありません", i))
			continue
		}
		if p.Name == "" {
			p.Name = p.Key
		}
		p.Version = VersionOf(p.Package)
		c.byKey[p.Key] = len(c.plugins)
		c.plugins = append(c.plugins, p)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

// VersionOf は "netbox-topology-views==4.2.0" から "4.2.0" を取り出す。
func VersionOf(pkg string) string {
	_, v, ok := strings.Cut(pkg, "==")
	if !ok {
		return ""
	}
	v = strings.TrimSpace(v)
	// 環境マーカーや後続の指定（"; python_version…"、", <5"）は除く
	if i := strings.IndexAny(v, " ;,"); i >= 0 {
		v = v[:i]
	}
	return v
}

func (c *Catalog) Plugins() []Plugin {
	out := make([]Plugin, len(c.plugins))
	copy(out, c.plugins)
	return out
}

func (c *Catalog) Has(key string) bool {
	_, ok := c.byKey[key]
	return ok
}
