package token

import (
	"crypto/sha256"
	"strings"
	"testing"
)

func TestNewAndHash(t *testing.T) {
	s, h, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 43 || EncodedLen != 43 {
		t.Errorf("長さが違います: %d", len(s))
	}
	if strings.ContainsAny(s, "+/=") {
		t.Errorf("URL に使えない文字が入っています: %s", s)
	}
	got, err := Hash(s)
	if err != nil || got != h || got != sha256.Sum256([]byte(s)) {
		t.Errorf("ハッシュが一致しません")
	}
	s2, _, _ := New()
	if s == s2 {
		t.Error("毎回違うトークンのはず")
	}
}

func TestHashInvalid(t *testing.T) {
	for _, s := range []string{"", "short", strings.Repeat("a", 44), strings.Repeat("!", 43), strings.Repeat("a", 42) + "="} {
		if _, err := Hash(s); err != ErrInvalid {
			t.Errorf("%q: ErrInvalid のはず: %v", s, err)
		}
	}
}
