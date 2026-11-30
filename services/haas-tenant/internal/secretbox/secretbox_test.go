package secretbox

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"testing"
)

func newKey(t *testing.T) []byte {
	k := make([]byte, KeyLen)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestParseKey(t *testing.T) {
	k := newKey(t)
	for name, in := range map[string][]byte{
		"hex":          []byte(hex.EncodeToString(k) + "\n"),
		"base64":       []byte(base64.StdEncoding.EncodeToString(k)),
		"base64url":    []byte(base64.RawURLEncoding.EncodeToString(k) + "\r\n"),
		"そのままの 32 バイト": k,
	} {
		got, err := ParseKey(in)
		if err != nil || !bytes.Equal(got, k) {
			t.Errorf("%s: %x %v", name, got, err)
		}
	}
	for name, in := range map[string][]byte{
		"短い":         []byte("abc"),
		"16 進 62 文字": []byte(hex.EncodeToString(k)[:62]),
		"空":          nil,
	} {
		if _, err := ParseKey(in); err == nil {
			t.Errorf("%s: 受け付けてしまった", name)
		}
	}
}

func TestSealOpen(t *testing.T) {
	b, err := New(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("hskey-api-abcdefghijkl-0123456789")
	s1, err := b.Seal(secret, "api_key:01H")
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := b.Seal(secret, "api_key:01H")
	if bytes.Equal(s1, s2) {
		t.Error("同じ平文で同じ暗号文になった（nonce が使い回されている）")
	}
	if bytes.Contains(s1, secret) {
		t.Error("暗号文に平文が入っている")
	}
	got, err := b.Open(s1, "api_key:01H")
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("Open: %q %v", got, err)
	}
	// 別の行・別の用途の値としては開けない
	if _, err := b.Open(s1, "api_key:01J"); !errors.Is(err, ErrDecrypt) {
		t.Errorf("別の行で開けた: %v", err)
	}
	if _, err := b.Open(s1, "oidc_client_secret:01H"); !errors.Is(err, ErrDecrypt) {
		t.Errorf("別の用途で開けた: %v", err)
	}
	// 鍵が違えば開けない
	other, _ := New(newKey(t))
	if _, err := other.Open(s1, "api_key:01H"); !errors.Is(err, ErrDecrypt) {
		t.Errorf("別の鍵で開けた: %v", err)
	}
	// 壊れた値
	bad := append([]byte(nil), s1...)
	bad[len(bad)-1] ^= 1
	for _, v := range [][]byte{nil, {1}, bad, append([]byte{2}, s1[1:]...)} {
		if _, err := b.Open(v, "api_key:01H"); !errors.Is(err, ErrDecrypt) {
			t.Errorf("壊れた値を開けた: %x", v)
		}
	}
	if _, err := New([]byte("short")); err == nil {
		t.Error("短い鍵を受け付けた")
	}
}
