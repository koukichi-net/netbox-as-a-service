// Package catalog は plugins/catalog.yaml を読む。
package catalog

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"

	"go.yaml.in/yaml/v3"
)

type Plugin struct {
	Key      string         `yaml:"key"`
	Name     string         `yaml:"name"`
	Package  string         `yaml:"package"`
	Summary  string         `yaml:"summary"`
	Homepage string         `yaml:"homepage"`
	Config   map[string]any `yaml:"config"`
}

type Catalog struct {
	Plugins []Plugin `yaml:"plugins"`
	byKey   map[string]*Plugin
}

var keyRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

func Load(path string) (*Catalog, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func Parse(b []byte) (*Catalog, error) {
	var c Catalog
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	c.byKey = make(map[string]*Plugin, len(c.Plugins))
	for i := range c.Plugins {
		p := &c.Plugins[i]
		if !keyRe.MatchString(p.Key) {
			return nil, fmt.Errorf("catalog: invalid key %q", p.Key)
		}
		if _, dup := c.byKey[p.Key]; dup {
			return nil, fmt.Errorf("catalog: duplicate key %q", p.Key)
		}
		// JSON に変換できない設定（キーが文字列でないなど）はここで弾く
		if _, err := json.Marshal(p.Config); err != nil {
			return nil, fmt.Errorf("catalog: %s: config is not JSON-compatible: %w", p.Key, err)
		}
		c.byKey[p.Key] = p
	}
	return &c, nil
}

func (c *Catalog) Get(key string) (*Plugin, bool) {
	if c == nil {
		return nil, false
	}
	p, ok := c.byKey[key]
	return p, ok
}
