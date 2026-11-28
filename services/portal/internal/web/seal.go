package web

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
)

// sealer は Cookie に入れる値を AES-256-GCM で暗号化する。サーバー側に状態を持たない。
// Cookie の名前を追加データに入れ、別の Cookie の値を差し替えて使えないようにする。
type sealer struct{ aead cipher.AEAD }

// deriveKey は SESSION_KEY から用途ごとの鍵を導く。
func deriveKey(secret []byte, purpose string) ([]byte, error) {
	return hkdf.Key(sha256.New, secret, nil, "naas-portal/"+purpose, 32)
}

func newSealer(secret []byte, purpose string) (*sealer, error) {
	k, err := deriveKey(secret, purpose)
	if err != nil {
		return nil, err
	}
	b, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(b)
	if err != nil {
		return nil, err
	}
	return &sealer{aead: g}, nil
}

func (s *sealer) seal(name string, v any) (string, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := s.aead.Seal(nonce, nonce, plain, []byte(name))
	return base64.RawURLEncoding.EncodeToString(out), nil
}

var errSealed = errors.New("sealed value is invalid")

func (s *sealer) open(name, val string, v any) error {
	raw, err := base64.RawURLEncoding.DecodeString(val)
	if err != nil || len(raw) < s.aead.NonceSize() {
		return errSealed
	}
	n := s.aead.NonceSize()
	plain, err := s.aead.Open(nil, raw[:n], raw[n:], []byte(name))
	if err != nil {
		return errSealed
	}
	if err := json.Unmarshal(plain, v); err != nil {
		return errSealed
	}
	return nil
}
