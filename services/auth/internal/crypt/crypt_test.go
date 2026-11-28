package crypt

import (
	"bytes"
	"strings"
	"testing"
)

func TestNewRejectsShortKey(t *testing.T) {
	if _, err := New([]byte(strings.Repeat("k", 31))); err == nil {
		t.Error("31 バイトはエラーのはず")
	}
	if _, err := New([]byte(strings.Repeat("k", 32))); err != nil {
		t.Error(err)
	}
}

func TestKeysDifferPerPurpose(t *testing.T) {
	k, _ := New([]byte(strings.Repeat("m", 40)))
	seen := map[string]string{}
	for _, info := range []string{InfoDBAtRest, InfoOPCrypto, InfoCSRF, InfoSealedCke} {
		b := k.Key(info)
		if len(b) != 32 {
			t.Fatalf("%s: %d バイト", info, len(b))
		}
		if prev, ok := seen[string(b)]; ok {
			t.Errorf("%s と %s が同じ鍵です", info, prev)
		}
		seen[string(b)] = info
		if !bytes.Equal(b, k.Key(info)) {
			t.Errorf("%s: 同じ info なら同じ鍵のはず", info)
		}
	}
	other, _ := New([]byte(strings.Repeat("n", 40)))
	if bytes.Equal(k.Key(InfoCSRF), other.Key(InfoCSRF)) {
		t.Error("マスター鍵が違えば鍵も違うはず")
	}
	if bytes.Contains(k.Key(InfoCSRF), []byte(strings.Repeat("m", 8))) {
		t.Error("マスター鍵がそのまま出てはいけない")
	}
}

func TestSealOpen(t *testing.T) {
	k, _ := New([]byte(strings.Repeat("m", 40)))
	a, err := k.AEAD(InfoDBAtRest)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := a.Seal([]byte("secret"), []byte("secrets:x"))
	if err != nil {
		t.Fatal(err)
	}
	if !IsSealed(ct) || bytes.Contains(ct, []byte("secret")) {
		t.Fatalf("暗号文: %q", ct)
	}
	if p, err := a.Open(ct, []byte("secrets:x")); err != nil || string(p) != "secret" {
		t.Fatalf("%q %v", p, err)
	}
	if _, err := a.Open(ct, []byte("secrets:y")); err == nil {
		t.Error("aad が違えば復号できないはず")
	}
	ct2, _ := a.Seal([]byte("secret"), []byte("secrets:x"))
	if bytes.Equal(ct, ct2) {
		t.Error("nonce は毎回変わるはず")
	}
	bad := bytes.Clone(ct)
	bad[len(bad)-1] ^= 1
	if _, err := a.Open(bad, []byte("secrets:x")); err == nil {
		t.Error("改ざんは弾くはず")
	}
	if _, err := a.Open([]byte("plain"), nil); err == nil {
		t.Error("平文は弾くはず")
	}
	other, _ := New([]byte(strings.Repeat("n", 40)))
	oa, _ := other.AEAD(InfoDBAtRest)
	if _, err := oa.Open(ct, []byte("secrets:x")); err == nil {
		t.Error("別の鍵では復号できないはず")
	}
}
