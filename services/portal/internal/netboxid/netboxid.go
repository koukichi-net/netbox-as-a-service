// Package netboxid は netbox_id（テナントのサブドメイン名）の規則（design.md 5 章）。
// tenant の internal/netboxid と同じ規則を、portal の検査と偽の tenant（fakeupstream）の両方で使う。
package netboxid

import (
	"regexp"
	"strings"
)

const (
	MinLen = 3
	MaxLen = 30
)

// 検査に通らなかった理由（tenant の availability の reason と同じ）。
const (
	ReasonInvalidFormat = "invalid_format"
	ReasonReserved      = "reserved"
	ReasonTaken         = "taken"
)

var pattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

var reserved = map[string]bool{}

func init() {
	for _, w := range strings.Fields("www admin api app portal mail smtp mx ns ns1 ns2 traefik status static assets auth login naas netbox root support help docs test localhost") {
		reserved[w] = true
	}
}

// Normalize は検査の前に入力をそろえる（前後の空白を除き、小文字にする）。
func Normalize(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// Check は正規化済みの値を検査し、使えなければ理由を返す（使えるときは空）。一意性は扱わない。
func Check(id string) string {
	if len(id) < MinLen || len(id) > MaxLen || !pattern.MatchString(id) {
		return ReasonInvalidFormat
	}
	if reserved[id] {
		return ReasonReserved
	}
	return ""
}
