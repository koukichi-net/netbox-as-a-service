package password

import (
	"context"
	"strings"
	"testing"
)

// テストを速くするため、小さいパラメータを使う
var fast = Params{Memory: 1024, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}

func TestHashAndVerify(t *testing.T) {
	ctx := context.Background()
	h := NewHasher(fast, 2)
	for _, pw := range []string{"correct horse battery", "日本語のパスワードです１２", strings.Repeat("x", 256)} {
		enc, err := h.Hash(ctx, pw)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(enc, "$argon2id$v=19$m=1024,t=1,p=1$") {
			t.Errorf("形式が違います: %s", enc)
		}
		ok, err := h.Verify(ctx, pw, enc)
		if err != nil || !ok {
			t.Errorf("一致するはず: ok=%v err=%v", ok, err)
		}
		ok, err = h.Verify(ctx, pw+"x", enc)
		if err != nil || ok {
			t.Errorf("一致しないはず: ok=%v err=%v", ok, err)
		}
	}
}

func TestSaltIsRandom(t *testing.T) {
	ctx := context.Background()
	h := NewHasher(fast, 1)
	a, _ := h.Hash(ctx, "same password!!")
	b, _ := h.Hash(ctx, "same password!!")
	if a == b {
		t.Error("同じパスワードでもハッシュは毎回違うはず")
	}
}

func TestDefaultParams(t *testing.T) {
	ctx := context.Background()
	h := NewHasher(DefaultParams, 1)
	enc, err := h.Hash(ctx, "default params pw")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(enc, "$m=19456,t=2,p=1$") {
		t.Errorf("既定のパラメータが使われていません: %s", enc)
	}
	if h.NeedsRehash(enc) {
		t.Error("同じパラメータなら作り直し不要のはず")
	}
	// 別のパラメータで作ったハッシュも、そのパラメータで検証できる
	old, _ := NewHasher(fast, 1).Hash(ctx, "default params pw")
	if ok, err := h.Verify(ctx, "default params pw", old); err != nil || !ok {
		t.Errorf("古いパラメータのハッシュを検証できません: %v %v", ok, err)
	}
	if !h.NeedsRehash(old) {
		t.Error("パラメータが違えば作り直しが必要のはず")
	}
}

func TestVerifyMalformed(t *testing.T) {
	h := NewHasher(fast, 1)
	for _, enc := range []string{
		"",
		"plain",
		"$argon2i$v=19$m=1024,t=1,p=1$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaA",
		"$argon2id$v=18$m=1024,t=1,p=1$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaA",
		"$argon2id$v=19$m=99999999,t=1,p=1$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaA",
		"$argon2id$v=19$m=1024,t=0,p=1$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaA",
		"$argon2id$v=19$m=1024,t=1,p=1$!!!$aGFzaGhhc2hoYXNoaGFzaA",
	} {
		if _, err := h.Verify(context.Background(), "x", enc); err != ErrMalformed {
			t.Errorf("%q: ErrMalformed のはず: %v", enc, err)
		}
	}
}

func TestVerifyDummy(t *testing.T) {
	h := NewHasher(fast, 1)
	// 例外を出さずに終わることだけを確かめる
	h.VerifyDummy(context.Background(), "anything")
}

func TestContextCancelWhileWaiting(t *testing.T) {
	h := NewHasher(fast, 1)
	h.sem <- struct{}{} // 枠を埋めておく
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Hash(ctx, "password1234"); err == nil {
		t.Error("キャンセル済みならエラーのはず")
	}
}
