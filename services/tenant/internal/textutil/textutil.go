// Package textutil は文字列の小さな共通処理。
package textutil

import "unicode/utf8"

// Truncate は n バイト以内に切り詰める（UTF-8 の文字の途中では切らない）。
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
