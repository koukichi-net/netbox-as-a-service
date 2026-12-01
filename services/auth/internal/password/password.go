// Package password は argon2id によるパスワードのハッシュと検証を行う。
package password

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/crypto/argon2"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// Params は argon2id のパラメータ。
type Params struct {
	Memory  uint32 // KiB
	Time    uint32
	Threads uint8
	SaltLen uint32
	KeyLen  uint32
}

// DefaultParams は OWASP の推奨値（m=19MiB, t=2, p=1）。
var DefaultParams = Params{Memory: 19 * 1024, Time: 2, Threads: 1, SaltLen: 16, KeyLen: 32}

// ErrMalformed は保存されたハッシュの形式が不正なときに返す。
var ErrMalformed = errors.New("password: ハッシュの形式が不正です")

// 検証時に受け付けるパラメータの上限。壊れた値や悪意のある値でメモリを使い切らないようにする。
const (
	maxMemory  = 1024 * 1024 // 1GiB
	maxTime    = 16
	maxThreads = 16
)

// Hasher はハッシュ計算の同時実行数を制限する。argon2id はメモリを多く使うため。
type Hasher struct {
	params Params
	sem    chan struct{}
	dummy  string
}

// NewHasher は Hasher を作る。concurrency が 0 以下なら CPU 数を使う。
func NewHasher(p Params, concurrency int) *Hasher {
	if concurrency <= 0 {
		concurrency = runtime.NumCPU()
	}
	h := &Hasher{params: p, sem: make(chan struct{}, concurrency)}
	// 存在しないユーザーでも同じ時間をかけるためのダミーハッシュ
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	h.dummy = encode(p, b[:p.SaltLen], argon2.IDKey(b, b[:p.SaltLen], p.Time, p.Memory, p.Threads, p.KeyLen))
	return h
}

// acquire は計算の枠が空くのを待つ。すぐに空かないときだけ、待った時間を span（password.wait）にする。
func (h *Hasher) acquire(ctx context.Context) error {
	select {
	case h.sem <- struct{}{}:
		return nil
	default:
	}
	_, span := telemetry.StartSpan(ctx, "password.wait")
	select {
	case h.sem <- struct{}{}:
		span.End()
		return nil
	case <-ctx.Done():
		telemetry.End(span, ctx.Err())
		return ctx.Err()
	}
}

func (h *Hasher) release() { <-h.sem }

// attrAlgorithm は password.hash と password.verify の属性。キーに password を入れない
// （Collector はキーに password、token、secret などを含む属性を消す。deploy/otel/config.yaml）。
var attrAlgorithm = attribute.String("hash.algorithm", "argon2id")

// Hash はパスワードをハッシュし、PHC 形式の文字列を返す。
// 枠の待ちと計算を span（password.hash）にする。
func (h *Hasher) Hash(ctx context.Context, password string) (_ string, err error) {
	ctx, span := telemetry.StartSpan(ctx, "password.hash", attrAlgorithm)
	defer func() { telemetry.End(span, err) }()
	salt := make([]byte, h.params.SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	if err := h.acquire(ctx); err != nil {
		return "", err
	}
	defer h.release()
	key := argon2.IDKey([]byte(password), salt, h.params.Time, h.params.Memory, h.params.Threads, h.params.KeyLen)
	return encode(h.params, salt, key), nil
}

// Verify はパスワードがハッシュと一致するかを確かめる。
// 枠の待ちと計算を span（password.verify）にする。一致しないことはエラーにしない（結果も属性に載せない）。
// 存在しないユーザーの照合（VerifyDummy）も同じ名前と属性にし、トレースから見分けられないようにする。
func (h *Hasher) Verify(ctx context.Context, password, encoded string) (_ bool, err error) {
	ctx, span := telemetry.StartSpan(ctx, "password.verify", attrAlgorithm)
	defer func() { telemetry.End(span, err) }()
	p, salt, want, err := decode(encoded)
	if err != nil {
		return false, err
	}
	if err := h.acquire(ctx); err != nil {
		return false, err
	}
	defer h.release()
	got := argon2.IDKey([]byte(password), salt, p.Time, p.Memory, p.Threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// VerifyDummy は存在しないユーザーのログインで、本物と同じだけ時間をかけるために使う。結果は常に false。
func (h *Hasher) VerifyDummy(ctx context.Context, password string) {
	_, _ = h.Verify(ctx, password, h.dummy)
}

// NeedsRehash は保存されたハッシュのパラメータが現在の設定と違うかを返す。
func (h *Hasher) NeedsRehash(encoded string) bool {
	p, salt, key, err := decode(encoded)
	if err != nil {
		return true
	}
	return p.Memory != h.params.Memory || p.Time != h.params.Time || p.Threads != h.params.Threads ||
		uint32(len(salt)) != h.params.SaltLen || uint32(len(key)) != h.params.KeyLen
}

func encode(p Params, salt, key []byte) string {
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, p.Memory, p.Time, p.Threads, b64.EncodeToString(salt), b64.EncodeToString(key))
}

func decode(encoded string) (Params, []byte, []byte, error) {
	var p Params
	parts := strings.Split(encoded, "$")
	// "", "argon2id", "v=19", "m=..,t=..,p=..", salt, hash
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return p, nil, nil, ErrMalformed
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return p, nil, nil, ErrMalformed
	}
	var threads uint32
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.Memory, &p.Time, &threads); err != nil {
		return p, nil, nil, ErrMalformed
	}
	if p.Memory == 0 || p.Memory > maxMemory || p.Time == 0 || p.Time > maxTime || threads == 0 || threads > maxThreads {
		return p, nil, nil, ErrMalformed
	}
	p.Threads = uint8(threads)
	b64 := base64.RawStdEncoding
	salt, err := b64.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return p, nil, nil, ErrMalformed
	}
	key, err := b64.DecodeString(parts[5])
	if err != nil || len(key) < 16 || len(key) > 128 {
		return p, nil, nil, ErrMalformed
	}
	return p, salt, key, nil
}
