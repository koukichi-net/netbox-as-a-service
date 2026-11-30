// Package stack はテナントごとの NetBox 一式（compose ファイル、秘密、Traefik 設定、状態）を扱う。
package stack

import (
	"fmt"
	"regexp"
)

// netbox_id の規則（設計書 5 章）。tenant でも検査済みだが、ファイル名やプロジェクト名、
// コマンドの引数に使う前にここでも必ず検査する。
var netboxIDRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func ValidateNetboxID(id string) error {
	if len(id) < 3 || len(id) > 30 || !netboxIDRe.MatchString(id) {
		return fmt.Errorf("invalid netbox_id %q", id)
	}
	return nil
}

var pluginKeyRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// ValidPluginKey はプラグインの key（Python のモジュール名）として正しいかを返す。
func ValidPluginKey(k string) bool { return pluginKeyRe.MatchString(k) }

// ProjectName は compose のプロジェクト名。
func ProjectName(id string) string { return "naas-t-" + id }

// EdgeAlias は tenant-edge 網での netbox の別名。
func EdgeAlias(id string) string { return "naas-t-" + id + "-netbox" }

// MCPAlias は tenant-edge 網での MCP サーバーの別名（netbox の別名とは末尾が違うので、ほかのテナントとぶつからない）。
func MCPAlias(id string) string { return "naas-t-" + id + "-mcp" }
