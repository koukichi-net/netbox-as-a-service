package haasid

import "testing"

func TestCheck(t *testing.T) {
	for id, want := range map[string]string{
		"office-vpn": "", "ab": ReasonInvalidFormat, "a--b": ReasonInvalidFormat, "-ab": ReasonInvalidFormat,
		"admin": ReasonReserved, "netbox": ReasonReserved, "derp": ReasonReserved, "headscale": ReasonReserved,
		"tailscale": ReasonReserved, "controlplane": ReasonReserved, "haas": ReasonReserved, "login": ReasonReserved,
	} {
		if got := Check(id); got != want {
			t.Errorf("%s: %q, want %q", id, got, want)
		}
	}
}
