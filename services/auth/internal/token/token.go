// Package token はセッションやメール確認に使う乱数トークンを扱う。
// 利用者に渡すのは 32 バイトの乱数を base64url にした文字列で、DB には SHA-256 だけを保存する。
package token

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
)

// RawLen はトークンの乱数部分のバイト数。
const RawLen = 32

// EncodedLen は base64url（パディングなし）にしたときの文字数。
var EncodedLen = base64.RawURLEncoding.EncodedLen(RawLen)

// ErrInvalid はトークンの形式が不正なときに返す。
var ErrInvalid = errors.New("token: 形式が不正です")

// New は新しいトークンと、その SHA-256 を返す。
func New() (string, [32]byte, error) {
	b := make([]byte, RawLen)
	if _, err := rand.Read(b); err != nil {
		return "", [32]byte{}, err
	}
	s := base64.RawURLEncoding.EncodeToString(b)
	return s, sha256.Sum256([]byte(s)), nil
}

// Hash はトークン文字列の SHA-256 を返す。形式が不正なら ErrInvalid を返す。
func Hash(s string) ([32]byte, error) {
	if len(s) != EncodedLen {
		return [32]byte{}, ErrInvalid
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) != RawLen {
		return [32]byte{}, ErrInvalid
	}
	return sha256.Sum256([]byte(s)), nil
}
