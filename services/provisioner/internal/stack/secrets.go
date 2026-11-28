package stack

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
)

// Secrets はテナント 1 つ分の秘密。一度作ったら STATE_DIR に保存し、再試行や reconfigure では同じ値を使う。
type Secrets struct {
	PostgresPassword string `json:"postgres_password"`
	RedisPassword    string `json:"redis_password"`
	SecretKey        string `json:"secret_key"`
	APITokenPepper   string `json:"api_token_pepper"`
}

const (
	alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	// 管理者の初期パスワードはメールで読むので、見間違えやすい文字（0 O 1 l I）を除く
	readableUpper = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	readableLower = "abcdefghijkmnopqrstuvwxyz"
	readableDigit = "23456789"
)

// 秘密には英数字だけを使う。compose の変数展開（$）やシェル、YAML の引用で問題が起きないようにするため。
func randomString(n int, alphabet string) (string, error) {
	var b strings.Builder
	b.Grow(n)
	max := big.NewInt(int64(len(alphabet)))
	for range n {
		i, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b.WriteByte(alphabet[i.Int64()])
	}
	return b.String(), nil
}

func NewSecrets() (*Secrets, error) {
	var s Secrets
	var err error
	gen := func(n int) string {
		if err != nil {
			return ""
		}
		var v string
		v, err = randomString(n, alnum)
		return v
	}
	s.PostgresPassword = gen(40)
	s.RedisPassword = gen(40)
	s.SecretKey = gen(64)      // NetBox は 50 文字以上を求める
	s.APITokenPepper = gen(64) // 同上
	if err != nil {
		return nil, fmt.Errorf("generate secrets: %w", err)
	}
	return &s, nil
}

// NewAdminPassword は大文字・小文字・数字をそれぞれ含む 20 文字のパスワードを作る。
func NewAdminPassword() (string, error) {
	all := readableUpper + readableLower + readableDigit
	for {
		p, err := randomString(20, all)
		if err != nil {
			return "", err
		}
		if strings.ContainsAny(p, readableUpper) && strings.ContainsAny(p, readableLower) && strings.ContainsAny(p, readableDigit) {
			return p, nil
		}
	}
}

func (s *Secrets) valid() bool {
	return len(s.PostgresPassword) >= 16 && len(s.RedisPassword) >= 16 &&
		len(s.SecretKey) >= 50 && len(s.APITokenPepper) >= 50
}

// Values は伏せ字にすべき値の一覧（エラーメッセージから秘密を消すのに使う）。
func (s *Secrets) Values() []string {
	return []string{s.PostgresPassword, s.RedisPassword, s.SecretKey, s.APITokenPepper}
}
