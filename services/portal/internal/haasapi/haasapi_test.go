package haasapi

import (
	"encoding/json"
	"testing"
)

// 裏側（haas-control）が報告した形の応答を読める。
func TestDecodeControlShapes(t *testing.T) {
	var n Node
	raw := `{"id":"12","name":"nas","hostname":"ds220","user":null,"ip_addresses":["100.64.0.5","fd7a:115c:a1e0::5"],"online":false,
		"last_seen":"2026-11-30T01:02:03Z","expiry":"0001-01-01T00:00:00Z","expired":false,"created_at":"2026-11-01T00:00:00Z",
		"register_method":"auth_key","tags":["tag:server"],"approved_routes":[],"available_routes":["10.0.0.0/24"],"subnet_routes":[]}`
	if err := json.Unmarshal([]byte(raw), &n); err != nil {
		t.Fatal(err)
	}
	if n.ID != "12" || n.User != nil || n.UserID() != "" || Valid(n.Expiry) || !Valid(n.LastSeen) || n.RegisterMethod != "auth_key" {
		t.Errorf("%+v", n)
	}
	var u User
	if err := json.Unmarshal([]byte(`{"id":7,"name":"sato"}`), &u); err != nil || u.ID != "7" {
		t.Errorf("numeric id: %v %+v", err, u)
	}
	var k APIKey
	if err := json.Unmarshal([]byte(`{"id":"3","prefix":"abc","display_prefix":"abc***","expired":true}`), &k); err != nil || !k.Expired || k.DisplayPrefix != "abc***" {
		t.Errorf("%v %+v", err, k)
	}
	var p Policy
	if err := json.Unmarshal([]byte(`{"policy":"","updated_at":null,"stored":false}`), &p); err != nil || p.Stored {
		t.Errorf("%v %+v", err, p)
	}
}

func TestDocWithKeepsUnknownAndStripsReadOnly(t *testing.T) {
	d := Doc{"dns": map[string]any{"magic_dns": true, "future_key": "x"}, "oidc": map[string]any{"client_secret_set": true, "issuer": "i"}, "future": 1.0}
	next, err := d.With("dns", map[string]any{"magic_dns": false})
	if err != nil {
		t.Fatal(err)
	}
	put := next.forPut()
	dns := put["dns"].(map[string]any)
	if dns["magic_dns"] != false || dns["future_key"] != "x" || put["future"] != 1.0 {
		t.Errorf("%v", put)
	}
	if _, ok := put["oidc"].(map[string]any)["client_secret_set"]; ok {
		t.Error("client_secret_set kept")
	}
	if d["dns"].(map[string]any)["magic_dns"] != true {
		t.Error("original changed")
	}
}

func TestDiffMasksSecret(t *testing.T) {
	ch := Diff(Doc{"oidc": map[string]any{"client_secret": ""}}, Doc{"oidc": map[string]any{"client_secret": "s"}, "dns": map[string]any{"nameservers": map[string]any{"split": map[string]any{"a.example": []any{"10.0.0.1"}}}}})
	if len(ch) != 2 || ch[1].After != "（設定あり）" || ch[0].After != "a.example → 10.0.0.1" {
		t.Errorf("%+v", ch)
	}
}
