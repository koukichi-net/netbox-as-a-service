package httpapi

import (
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/headscale"
)

// 応答の形（snake_case。Headscale の応答から使う項目だけを写す）。ID は Headscale と同じく文字列の数値。

type userOut struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	DisplayName string  `json:"display_name"`
	Email       string  `json:"email"`
	Provider    string  `json:"provider"`
	CreatedAt   *string `json:"created_at"`
}

// userRef は端末やキーに付くユーザー（ID と名前だけ）。
type userRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type nodeOut struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Hostname        string   `json:"hostname"`
	User            *userRef `json:"user"`
	IPAddresses     []string `json:"ip_addresses"`
	Online          bool     `json:"online"`
	LastSeen        *string  `json:"last_seen"`
	Expiry          *string  `json:"expiry"`
	Expired         bool     `json:"expired"`
	CreatedAt       *string  `json:"created_at"`
	RegisterMethod  string   `json:"register_method"`
	Tags            []string `json:"tags"`
	ApprovedRoutes  []string `json:"approved_routes"`
	AvailableRoutes []string `json:"available_routes"`
	SubnetRoutes    []string `json:"subnet_routes"`
}

type preAuthKeyOut struct {
	ID         string   `json:"id"`
	User       *userRef `json:"user"`
	KeyPrefix  string   `json:"key_prefix"`
	Key        string   `json:"key,omitempty"`
	Reusable   bool     `json:"reusable"`
	Ephemeral  bool     `json:"ephemeral"`
	Used       bool     `json:"used"`
	Expiration *string  `json:"expiration"`
	Expired    bool     `json:"expired"`
	CreatedAt  *string  `json:"created_at"`
	Tags       []string `json:"tags"`
}

type apiKeyOut struct {
	ID            string  `json:"id"`
	Prefix        string  `json:"prefix"`
	DisplayPrefix string  `json:"display_prefix"`
	Key           string  `json:"key,omitempty"`
	Expiration    *string `json:"expiration"`
	Expired       bool    `json:"expired"`
	CreatedAt     *string `json:"created_at"`
	LastSeen      *string `json:"last_seen"`
}

type policyOut struct {
	Policy    string  `json:"policy"`
	UpdatedAt *string `json:"updated_at"`
	// Stored は一度でも保存されたか（false なら Headscale は全許可で動いている）
	Stored bool `json:"stored"`
}

// ts は時刻を RFC 3339（UTC、秒まで）にする。null とゼロの時刻は null。
func ts(t *time.Time) *string {
	if t == nil || t.IsZero() || t.Unix() <= 0 {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

func past(t *time.Time, now time.Time) bool {
	return t != nil && !t.IsZero() && t.Unix() > 0 && !t.After(now)
}

func strs(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func toUser(u *headscale.User) userOut {
	return userOut{ID: u.ID, Name: u.Name, DisplayName: u.DisplayName, Email: u.Email, Provider: u.Provider, CreatedAt: ts(u.CreatedAt)}
}

func toUserRef(u *headscale.User) *userRef {
	if u == nil || u.ID == "" {
		return nil
	}
	return &userRef{ID: u.ID, Name: u.Name}
}

func toNode(n *headscale.Node, now time.Time) nodeOut {
	o := nodeOut{
		ID:              n.ID,
		Name:            n.GivenName,
		Hostname:        n.Name,
		IPAddresses:     strs(n.IPAddresses),
		Online:          n.Online,
		LastSeen:        ts(n.LastSeen),
		Expiry:          ts(n.Expiry),
		Expired:         past(n.Expiry, now),
		CreatedAt:       ts(n.CreatedAt),
		RegisterMethod:  registerMethod(n.RegisterMethod),
		Tags:            strs(n.Tags),
		ApprovedRoutes:  strs(n.ApprovedRoutes),
		AvailableRoutes: strs(n.AvailableRoutes),
		SubnetRoutes:    strs(n.SubnetRoutes),
	}
	if o.Name == "" {
		o.Name = n.Name
	}
	// タグの付いた端末はユーザーのものではない（Headscale の一覧は代わりに tagged-devices を入れる）
	if len(n.Tags) == 0 {
		o.User = toUserRef(n.User)
	}
	return o
}

// registerMethod は REGISTER_METHOD_AUTH_KEY を auth_key のように短くする。
func registerMethod(s string) string {
	s = strings.ToLower(strings.TrimPrefix(s, "REGISTER_METHOD_"))
	if s == "" {
		return "unspecified"
	}
	return s
}

func toPreAuthKey(k *headscale.PreAuthKey, now time.Time) preAuthKeyOut {
	o := preAuthKeyOut{
		ID:         k.ID,
		User:       toUserRef(k.User),
		Reusable:   k.Reusable,
		Ephemeral:  k.Ephemeral,
		Used:       k.Used,
		Expiration: ts(k.Expiration),
		Expired:    past(k.Expiration, now),
		CreatedAt:  ts(k.CreatedAt),
		Tags:       strs(k.ACLTags),
	}
	// 一覧の key は伏せた形（hskey-auth-<接頭辞>-***）。古い形のキーは本体がそのまま来るので出さない
	if strings.HasPrefix(k.Key, "hskey-auth-") && strings.HasSuffix(k.Key, "-***") {
		o.KeyPrefix = k.Key
	}
	return o
}

func toAPIKey(k *headscale.APIKey, now time.Time) apiKeyOut {
	p := headscale.NormalizeAPIKeyPrefix(k.Prefix)
	return apiKeyOut{
		ID:            k.ID,
		Prefix:        p,
		DisplayPrefix: displayAPIKeyPrefix(p),
		Expiration:    ts(k.Expiration),
		Expired:       past(k.Expiration, now),
		CreatedAt:     ts(k.CreatedAt),
		LastSeen:      ts(k.LastSeen),
	}
}

func displayAPIKeyPrefix(p string) string {
	switch len(p) {
	case 0:
		return ""
	case 12:
		return "hskey-api-" + p + "-***"
	default:
		return p + "***"
	}
}

func toPolicy(p *headscale.Policy) policyOut {
	return policyOut{Policy: p.Policy, UpdatedAt: ts(p.UpdatedAt), Stored: true}
}
