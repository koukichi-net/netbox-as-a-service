// Package crypt は MASTER_KEY から用途ごとの鍵を導き、DB に置く秘密を暗号化する。
// 鍵は HKDF-SHA256 で用途ごとの info を変えて導き、同じ鍵を AES と HMAC の両方には使わない。
package crypt

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

// MinMasterKeyLen は MASTER_KEY の最小のバイト数。
const MinMasterKeyLen = 32

// 用途ごとの info。値を変えると、その用途で作った暗号文や署名がすべて使えなくなる。
const (
	InfoDBAtRest  = "naas-auth/db-at-rest/aes-gcm/v1"        // secrets 表と署名鍵の暗号化
	InfoOPCrypto  = "naas-auth/oidc-token-crypto/aes/v1"     // アクセストークンと認可コード（zitadel/oidc の CryptoKey）
	InfoCSRF      = "naas-auth/csrf/hmac-sha256/v1"          // CSRF トークン
	InfoSealedCke = "naas-auth/sealed-cookie/hmac-sha256/v1" // 署名付きの短い Cookie
)

// magic は暗号化した値の先頭に付ける印。平文の古い行と見分けるのに使う。
var magic = []byte("\x00iidenc1")

// ErrDecrypt は復号できないとき（鍵の違い、改ざん、別の行の値）に返す。
var ErrDecrypt = errors.New("crypt: 復号できません（MASTER_KEY が暗号化したときと違うか、値が壊れています）")

// Keyring はマスター鍵を持ち、用途ごとの鍵を導く。
type Keyring struct {
	master []byte
}

// New はマスター鍵から Keyring を作る。
func New(master []byte) (*Keyring, error) {
	if len(master) < MinMasterKeyLen {
		return nil, fmt.Errorf("MASTER_KEY は %d バイト以上にしてください", MinMasterKeyLen)
	}
	return &Keyring{master: bytes.Clone(master)}, nil
}

// Key は info の用途の 32 バイトの鍵を返す。
func (k *Keyring) Key(info string) []byte {
	b, err := hkdf.Key(sha256.New, k.master, nil, info, 32)
	if err != nil {
		// 長さ 32 は SHA-256 の HKDF の上限に収まるので、ここには来ない
		panic(err)
	}
	return b
}

// Key32 は Key を配列で返す（zitadel/oidc の CryptoKey 用）。
func (k *Keyring) Key32(info string) [32]byte {
	var out [32]byte
	copy(out[:], k.Key(info))
	return out
}

// AEAD は DB に置く値の暗号化（AES-256-GCM）。
type AEAD struct {
	gcm cipher.AEAD
}

// AEAD は info の用途の AEAD を返す。
func (k *Keyring) AEAD(info string) (*AEAD, error) {
	block, err := aes.NewCipher(k.Key(info))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &AEAD{gcm: gcm}, nil
}

// Seal は plain を暗号化する。aad（表と行の名前など）を変えると復号できないので、行の入れ替えを防げる。
// 形式は magic || nonce || 暗号文。
func (a *AEAD) Seal(plain, aad []byte) ([]byte, error) {
	nonce := make([]byte, a.gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(magic)+len(nonce)+len(plain)+a.gcm.Overhead())
	out = append(out, magic...)
	out = append(out, nonce...)
	return a.gcm.Seal(out, nonce, plain, aad), nil
}

// Open は Seal の値を復号する。
func (a *AEAD) Open(data, aad []byte) ([]byte, error) {
	if !IsSealed(data) {
		return nil, ErrDecrypt
	}
	rest := data[len(magic):]
	ns := a.gcm.NonceSize()
	if len(rest) < ns+a.gcm.Overhead() {
		return nil, ErrDecrypt
	}
	plain, err := a.gcm.Open(nil, rest[:ns], rest[ns:], aad)
	if err != nil {
		return nil, ErrDecrypt
	}
	return plain, nil
}

// IsSealed は Seal で作った形かを返す（平文の古い行を見分ける）。
func IsSealed(data []byte) bool { return bytes.HasPrefix(data, magic) }
