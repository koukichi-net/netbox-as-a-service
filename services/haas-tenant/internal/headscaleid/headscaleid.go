// Package headscaleid は headscale_id（テナントのサブドメイン名）の規則を扱う。
// 規則は NaaS の netbox_id と同じで、予約語に HaaS のものを足す（haas-design.md 5.1）。
package headscaleid

import (
	"regexp"
	"strings"
)

const (
	MinLen = 3
	MaxLen = 30
)

// 検査に通らなかった理由。availability API の reason にそのまま使う。
const (
	ReasonInvalidFormat = "invalid_format"
	ReasonReserved      = "reserved"
	ReasonTaken         = "taken"
)

var pattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

var reserved = map[string]struct{}{}

func init() {
	for _, w := range []string{
		// NaaS と同じもの
		"www", "admin", "api", "app", "portal", "mail", "smtp", "mx", "ns", "ns1", "ns2",
		"traefik", "status", "static", "assets", "auth", "login", "naas", "netbox", "root",
		"support", "help", "docs", "test", "localhost",
		// HaaS で足すもの
		"haas", "headscale", "tailscale", "derp", "controlplane",
	} {
		reserved[w] = struct{}{}
	}
}

// Normalize は入力を検査の前にそろえる（前後の空白を除き、小文字にする）。
func Normalize(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// Check は正規化済みの値を検査し、使えなければ理由を返す。使えるときは空文字。
// 一意性（taken）は DB を見ないと分からないので、ここでは扱わない。
func Check(id string) string {
	if len(id) < MinLen || len(id) > MaxLen || !pattern.MatchString(id) {
		return ReasonInvalidFormat
	}
	if IsReserved(id) {
		return ReasonReserved
	}
	return ""
}

func IsReserved(id string) bool {
	_, ok := reserved[id]
	return ok
}
