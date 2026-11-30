// Package haasid は headscale_id（HaaS のテナントのサブドメイン名）の規則（docs/haas-design.md 5.1）。
// 形は NaaS の netbox_id と同じで、予約語は NaaS のものに HaaS の名前を足したもの。
// portal の検査と偽の haas-tenant（fakeupstream）の両方で使う。
package haasid

import "github.com/koukichi-net/netbox-as-a-service/services/portal/internal/netboxid"

// 検査に通らなかった理由（haas-tenant の availability の reason と同じ）。
const (
	ReasonInvalidFormat = netboxid.ReasonInvalidFormat
	ReasonReserved      = netboxid.ReasonReserved
	ReasonTaken         = netboxid.ReasonTaken
)

// extraReserved は NaaS の予約語に足すもの。
var extraReserved = map[string]bool{
	"haas": true, "headscale": true, "tailscale": true, "derp": true, "login": true, "controlplane": true,
}

// Normalize は検査の前に入力をそろえる（前後の空白を除き、小文字にする）。
func Normalize(s string) string { return netboxid.Normalize(s) }

// Check は正規化済みの値を検査し、使えなければ理由を返す（使えるときは空）。一意性は扱わない。
func Check(id string) string {
	if r := netboxid.Check(id); r != "" {
		return r
	}
	if extraReserved[id] {
		return ReasonReserved
	}
	return ""
}
