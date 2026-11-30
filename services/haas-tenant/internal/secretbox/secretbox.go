// Package secretbox は DB に入れる秘密（Headscale の API キー、OIDC のクライアントシークレット）を
// DATA_KEY_FILE の 32 バイトの鍵で暗号化する（AES-256-GCM）。
//
// 暗号文の形は「版（1 バイト）+ nonce（12 バイト）+ 暗号文とタグ」。
// 付加データ（AAD）に用途とインスタンスの ID を入れ、別の行や別の列に写した暗号文は復号できないようにする。
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// KeyLen は鍵のバイト数。
const KeyLen = 32

const version byte = 1

// ErrDecrypt は復号できないこと（鍵が違う、値が壊れている、別の行の値）。
var ErrDecrypt = errors.New("secretbox: 復号できません（DATA_KEY_FILE の鍵が暗号化したときと違うか、値が壊れています）")

// ParseKey は DATA_KEY_FILE の中身を鍵にする。16 進 64 文字、base64（32 バイト分）、そのままの 32 バイトのどれかを受け付ける。
// 前後の空白と改行は除く（16 進と base64 のとき）。
func ParseKey(raw []byte) ([]byte, error) {
	s := strings.TrimSpace(string(raw))
	if len(s) == 2*KeyLen {
		if b, err := hex.DecodeString(s); err == nil {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == KeyLen {
			return b, nil
		}
	}
	if len(raw) == KeyLen {
		return append([]byte(nil), raw...), nil
	}
	return nil, fmt.Errorf("鍵は 32 バイトにしてください（16 進 64 文字、base64、またはそのままの 32 バイト）")
}

// Box は暗号化と復号を行う。並行して使ってよい。
type Box struct{ aead cipher.AEAD }

func New(key []byte) (*Box, error) {
	if len(key) != KeyLen {
		return nil, fmt.Errorf("鍵は %d バイトにしてください", KeyLen)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// Seal は plaintext を暗号化する。aad には用途と行を表す文字列（例 "api_key:<instance_id>"）を渡す。
func (b *Box) Seal(plaintext []byte, aad string) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+len(nonce)+len(plaintext)+b.aead.Overhead())
	out = append(out, version)
	out = append(out, nonce...)
	return b.aead.Seal(out, nonce, plaintext, []byte(aad)), nil
}

// Open は Seal の結果を復号する。
func (b *Box) Open(sealed []byte, aad string) ([]byte, error) {
	ns := b.aead.NonceSize()
	if len(sealed) < 1+ns+b.aead.Overhead() || sealed[0] != version {
		return nil, ErrDecrypt
	}
	pt, err := b.aead.Open(nil, sealed[1:1+ns], sealed[1+ns:], []byte(aad))
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}
