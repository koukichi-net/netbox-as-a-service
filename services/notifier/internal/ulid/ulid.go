// Package ulid は ULID（時刻 48 ビット + 乱数 80 ビット、Crockford Base32 の 26 文字）を作る。
package ulid

import (
	"crypto/rand"
	"strings"
	"time"
)

const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// New は現在時刻の ULID を返す。
func New() string { return At(time.Now()) }

// At は指定した時刻の ULID を返す。
func At(t time.Time) string {
	var b [16]byte
	ms := uint64(t.UnixMilli())
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	if _, err := rand.Read(b[6:]); err != nil {
		panic(err)
	}
	return encode(b)
}

func encode(b [16]byte) string {
	// 128 ビットを先頭から 5 ビットずつ取る（先頭の 2 ビットは 0 として 130 ビット扱い）。
	var out [26]byte
	var acc uint32
	bits := 2 // 先頭に 0 を 2 ビット足す
	j := 0
	for _, x := range b {
		acc = acc<<8 | uint32(x)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out[j] = alphabet[(acc>>uint(bits))&31]
			j++
		}
	}
	return string(out[:])
}

// Valid は s が ULID の形（大文字の Crockford Base32 で 26 文字、先頭は 0〜7）かを返す。
func Valid(s string) bool {
	if len(s) != 26 || s[0] > '7' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(alphabet, s[i]) < 0 {
			return false
		}
	}
	return true
}
