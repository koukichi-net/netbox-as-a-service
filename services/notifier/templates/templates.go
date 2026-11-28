// Package templates はメールの文面を埋め込む。
//
// 1 通のメールにつき <template>.txt（件名と text/plain の本文）と <template>.html（HTML の本文）を置く。
// HTML の外枠は layout.html にまとめてある。文章を直すときはこのディレクトリのファイルだけを編集すればよい。
package templates

import "embed"

//go:embed *.txt *.html
var FS embed.FS
