package textutil

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// CleanLine はログの 1 行を、画面に文字として出せる形にする（docs/job-log-design.md 3.1）。
//   - ANSI のエスケープ（CSI の ESC [ … m、OSC の ESC ] … BEL など）は、列ごと除く
//   - タブと改行（\t \n \v \f \r）は空白 1 つにする（続いていれば 1 つにまとめる）
//   - そのほかの制御文字（C0、DEL、C1）と、表示の向きを変える文字（U+202E など）は除く
//   - UTF-8 として正しくないバイトは U+FFFD にする
//   - 末尾の空白は除く（行頭の字下げは残す）
func CleanLine(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false // 直前に、タブや改行を置き換えた空白を書いた
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == 0x1b:
			i = skipEscape(s, i+size)
			continue
		case r == 0x9b: // C1 の CSI
			i = skipCSI(s, i+size)
			continue
		case r == '\t' || r == '\n' || r == '\v' || r == '\f' || r == '\r':
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			i += size
			continue
		case r == utf8.RuneError && size == 1:
			b.WriteRune(utf8.RuneError)
		case unicode.IsControl(r) || isBidiControl(r):
			// 除く
		default:
			b.WriteRune(r)
		}
		lastSpace = false
		i += size
	}
	return strings.TrimRight(b.String(), " ")
}

// isBidiControl は表示の向きを変える文字（U+061C、U+200E、U+200F、U+202A〜U+202E、U+2066〜U+2069）。
func isBidiControl(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
}

// skipEscape は ESC の次（i）から、エスケープの列の終わりの次の位置を返す。
func skipEscape(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[':
		return skipCSI(s, i+1)
	case ']', 'P', 'X', '^', '_':
		// OSC、DCS、SOS、PM、APC：BEL か ST（ESC \）まで
		for j := i + 1; j < len(s); j++ {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
		}
		return len(s)
	}
	// ESC ( B のような形：中間のバイト（0x20〜0x2F）が続き、最後の 1 バイト（0x30〜0x7E）で終わる
	j := i
	for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
		j++
	}
	if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
		j++
	}
	return j
}

// skipCSI は CSI の引数（0x20〜0x3F）を読み飛ばし、最後の 1 バイト（0x40〜0x7E）の次の位置を返す。
func skipCSI(s string, i int) int {
	for i < len(s) && s[i] >= 0x20 && s[i] <= 0x3f {
		i++
	}
	if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
		i++
	}
	return i
}
