package oidcop

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/zitadel/oidc/v3/pkg/op"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/text/language"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/crypt"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

const (
	keyLockName = "naas_auth_signing_key"
	rsaBits     = 2048
)

type signingKey struct {
	id  string
	key *rsa.PrivateKey
}

func (k *signingKey) SignatureAlgorithm() jose.SignatureAlgorithm { return jose.RS256 }
func (k *signingKey) Key() any                                    { return k.key }
func (k *signingKey) ID() string                                  { return k.id }

// tracedKey は署名の計算を ctx の span の子（token.sign）にする鍵（計装が有効なときだけ使う）。
// ライブラリ（zitadel/oidc）は鍵を go-jose の Signer に渡すので、go-jose の OpaqueSigner として署名する。
// 署名は *rsa.PrivateKey を直接渡したときと同じ（RS256 = RSASSA-PKCS1-v1_5 と SHA-256。kid も同じ）。
type tracedKey struct {
	*signingKey
	ctx context.Context
}

func tracedSigningKey(ctx context.Context, k op.SigningKey) op.SigningKey {
	sk, ok := k.(*signingKey)
	if !ok {
		return k
	}
	return &tracedKey{signingKey: sk, ctx: ctx}
}

func (k *tracedKey) Key() any { return k }

// Public、Algs、SignPayload は jose.OpaqueSigner。
func (k *tracedKey) Public() *jose.JSONWebKey {
	return &jose.JSONWebKey{Key: &k.key.PublicKey, KeyID: k.id, Algorithm: string(jose.RS256), Use: "sig"}
}

func (k *tracedKey) Algs() []jose.SignatureAlgorithm { return []jose.SignatureAlgorithm{jose.RS256} }

func (k *tracedKey) SignPayload(payload []byte, alg jose.SignatureAlgorithm) (_ []byte, err error) {
	if alg != jose.RS256 {
		return nil, jose.ErrUnsupportedAlgorithm
	}
	// 属性のキーに token を入れない（Collector はキーに token、secret などを含む属性を消す。deploy/otel/config.yaml）
	_, span := telemetry.StartSpan(k.ctx, "token.sign", attribute.String("signature.algorithm", string(alg)))
	defer func() { telemetry.End(span, err) }()
	h := sha256.Sum256(payload)
	return rsa.SignPKCS1v15(rand.Reader, k.key, crypto.SHA256, h[:])
}

var _ jose.OpaqueSigner = (*tracedKey)(nil)

type publicKey struct{ *signingKey }

func (k publicKey) Algorithm() jose.SignatureAlgorithm { return jose.RS256 }
func (k publicKey) Use() string                        { return "sig" }
func (k publicKey) Key() any                           { return &k.key.PublicKey }

// KeySet は DB に保存した署名鍵。署名には最も新しい鍵を使い、退役していない鍵をすべて公開する。
type KeySet struct {
	keys []*signingKey
}

// Signing は署名に使う鍵を返す。
func (ks *KeySet) Signing() op.SigningKey { return ks.keys[0] }

// Public は公開する鍵を返す。
func (ks *KeySet) Public() []op.Key {
	out := make([]op.Key, 0, len(ks.keys))
	for _, k := range ks.keys {
		out = append(out, publicKey{k})
	}
	return out
}

// LoadKeys は署名鍵を読む。1 つもなければ RSA 2048 の鍵を作って保存する。DB の中の鍵は aead で暗号化する。
func LoadKeys(ctx context.Context, st *store.Store, aead *crypt.AEAD, newID func() string, now time.Time) (*KeySet, error) {
	var rows []store.SigningKey
	err := st.WithLock(ctx, keyLockName, func() error {
		var err error
		rows, err = st.ActiveSigningKeys(ctx, aead)
		if err != nil || len(rows) > 0 {
			return err
		}
		k, err := rsa.GenerateKey(rand.Reader, rsaBits)
		if err != nil {
			return err
		}
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			return err
		}
		row := store.SigningKey{ID: newID(), Algorithm: string(jose.RS256), PrivateKey: der, CreatedAt: now}
		if err := st.InsertSigningKey(ctx, row, aead); err != nil {
			return err
		}
		rows = []store.SigningKey{row}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("署名鍵を用意できません: %w", err)
	}
	ks := &KeySet{}
	for _, r := range rows {
		if r.Algorithm != string(jose.RS256) {
			continue
		}
		pk, err := x509.ParsePKCS8PrivateKey(r.PrivateKey)
		if err != nil {
			return nil, fmt.Errorf("署名鍵 %s を読めません: %w", r.ID, err)
		}
		rk, ok := pk.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("署名鍵 %s が RSA ではありません", r.ID)
		}
		ks.keys = append(ks.keys, &signingKey{id: r.ID, key: rk})
	}
	if len(ks.keys) == 0 {
		return nil, errors.New("使える署名鍵がありません")
	}
	return ks, nil
}

// SupportedScopes は扱うスコープ。
var SupportedScopes = []string{"openid", "profile", "email", ScopeGroups}

// SupportedClaims は出すクレーム。
var SupportedClaims = []string{"sub", "aud", "exp", "iat", "iss", "auth_time", "nonce", "amr", "azp", "at_hash", "c_hash",
	"name", "email", "email_verified", "groups"}

// NewProvider は OpenID Provider を作る。cryptoKey はアクセストークンと認可コードの暗号化に使う 32 バイトの鍵。
func NewProvider(s *Storage, issuer string, cryptoKey [32]byte, insecure bool) (*op.Provider, error) {
	cfg := &op.Config{
		CryptoKey:                cryptoKey,
		CryptoKeyId:              "k1",
		DefaultLogoutRedirectURI: issuer + "/logged-out",
		CodeMethodS256:           true,
		AuthMethodPost:           true,
		SupportedUILocales:       []language.Tag{language.Japanese},
		SupportedClaims:          SupportedClaims,
		SupportedScopes:          SupportedScopes,
	}
	opts := []op.Option{
		// 利用側はサーバーから呼ぶので、ブラウザー向けの CORS は付けない
		op.WithCORSOptions(nil),
	}
	if insecure {
		opts = append(opts, op.WithAllowInsecure())
	}
	return op.NewProvider(cfg, s, op.StaticIssuer(issuer), opts...)
}

// NewMemoryKeySet は DB を使わずに鍵を 1 つ作る（DB を使わない単体テスト用）。
func NewMemoryKeySet(id string) (*KeySet, error) {
	k, err := rsa.GenerateKey(rand.Reader, rsaBits)
	if err != nil {
		return nil, err
	}
	return &KeySet{keys: []*signingKey{{id: id, key: k}}}, nil
}
