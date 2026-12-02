package haasapi

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

// testdata の見本は、裏側の実装（services/haas-tenant の service/types.go と settings、services/haas-control の
// httpapi/convert.go と handlers.go）の応答の形から起こしたもの。裏側の形が変わったら、見本とここを直す。

// ignoredFields は裏側が返すが portal では使わない項目（型ごと）。見本にあって型に無い項目はこれだけにする。
var ignoredFields = map[string][]string{
	"Instance":   {"approved_by", "deleted_at", "ttl_days"},
	"User":       {"provider"},
	"Node":       {},
	"PreAuthKey": {},
	"APIKey":     {},
	"Policy":     {},
}

// missingOK は型にあるが裏側が返さない項目（型ごと）。Key は作成の応答にだけ入る。
var missingOK = map[string][]string{
	// active_job_type は処理中でなければ省かれる
	"Instance":   {"netbox_id", "plugins", "netbox_version", "netbox_image", "mcp_enabled", "mcp_url", "active_job_type"},
	"PreAuthKey": {"key"},
	"APIKey":     {"key"},
}

func readSample(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// jsonTags は構造体の json の名前（埋め込みの構造体の項目も含む）。
func jsonTags(rt reflect.Type) []string {
	var out []string
	for i := range rt.NumField() {
		f := rt.Field(i)
		if f.Anonymous {
			out = append(out, jsonTags(f.Type)...)
			continue
		}
		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if tag != "" && tag != "-" {
			out = append(out, tag)
		}
	}
	sort.Strings(out)
	return out
}

func has(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// checkFields は、型の項目と見本の項目が食い違っていないか（名前の書き間違い、増えた項目の見落とし）を確かめる。
func checkFields(t *testing.T, typeName string, v any, raws []json.RawMessage) {
	t.Helper()
	tags := jsonTags(reflect.TypeOf(v))
	for _, raw := range raws {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		for _, tag := range tags {
			if _, ok := m[tag]; !ok && !has(missingOK[typeName], tag) {
				t.Errorf("%s の %q が裏側の応答にありません", typeName, tag)
			}
		}
		for k := range m {
			if !has(tags, k) && !has(ignoredFields[typeName], k) {
				t.Errorf("裏側の応答の %q を %s で受け取っていません（使わないなら ignoredFields に足す）", k, typeName)
			}
		}
	}
}

func TestContractFields(t *testing.T) {
	var one struct {
		Instance json.RawMessage `json:"instance"`
	}
	readSample(t, "instance_running.json", &one)
	var list api.List[json.RawMessage]
	readSample(t, "instance_list.json", &list)
	checkFields(t, "Instance", Instance{}, append([]json.RawMessage{one.Instance}, list.Items...))

	items := func(name string) []json.RawMessage {
		var l struct {
			Items []json.RawMessage `json:"items"`
		}
		readSample(t, name, &l)
		return l.Items
	}
	field := func(name, key string) []json.RawMessage {
		var m map[string]json.RawMessage
		readSample(t, name, &m)
		return []json.RawMessage{m[key]}
	}
	checkFields(t, "User", User{}, items("control_users.json"))
	checkFields(t, "Node", Node{}, items("control_nodes.json"))
	checkFields(t, "PreAuthKey", PreAuthKey{}, append(items("control_preauthkeys.json"), field("control_preauthkey_created.json", "pre_auth_key")...))
	checkFields(t, "APIKey", APIKey{}, append(items("control_apikeys.json"), field("control_apikey_created.json", "api_key")...))
	var pol json.RawMessage
	readSample(t, "control_policy.json", &pol)
	checkFields(t, "Policy", Policy{}, []json.RawMessage{pol})
}

func TestContractDecode(t *testing.T) {
	var one struct {
		Instance Instance `json:"instance"`
	}
	readSample(t, "instance_running.json", &one)
	in := one.Instance
	if in.HeadscaleID != "office-vpn" || in.Status != api.StatusRunning || in.HeadscaleVersion != "0.29.8" || in.ExtendDays != 30 ||
		in.ExpiresAt == nil || !in.ExpiresAt.Equal(time.Date(2027, 1, 9, 1, 0, 0, 0, time.UTC)) || in.FQDN != "office-vpn.haas.iikanzi.com" {
		t.Errorf("instance: %+v", in)
	}
	var list api.List[Instance]
	readSample(t, "instance_list.json", &list)
	if list.Items[0].FailedJobType != api.JobProvision || list.Items[0].HeadscaleVersion != "" || *list.Items[1].QueuePosition != 2 {
		t.Errorf("list: %+v", list.Items)
	}

	var st struct {
		Settings Doc `json:"settings"`
	}
	readSample(t, "settings.json", &st)
	s := st.Settings.Typed()
	if s.DNS.BaseDomain != "office.tailnet.internal" || s.DNS.Nameservers.Split["corp.example.com"][0] != "10.20.0.53" ||
		!s.OIDC.Enabled || !s.OIDC.ClientSecretSet || s.OIDC.PKCE.Method != "S256" || s.Node.EphemeralInactivityTimeout != "30m" {
		t.Errorf("settings: %+v", s)
	}
	var imp ImportResult
	readSample(t, "import.json", &imp)
	if imp.Settings.Typed().OIDC.Enabled || len(imp.Ignored) != 3 || imp.Ignored[2].Reason != ReasonSecret || imp.Ignored[2].Key != "oidc.client_secret" {
		t.Errorf("import: %+v", imp)
	}

	var users struct{ Items []User }
	readSample(t, "control_users.json", &users)
	if users.Items[0].ID != "1" || users.Items[1].CreatedAt.Year() > 1 {
		t.Errorf("users: %+v", users.Items)
	}
	var nodes struct{ Items []Node }
	readSample(t, "control_nodes.json", &nodes)
	if n := nodes.Items[1]; n.User != nil || !n.Expired || n.Tags[0] != "tag:server" || Valid(nodes.Items[0].Expiry) {
		t.Errorf("nodes: %+v", nodes.Items)
	}
	var created struct {
		Key PreAuthKey `json:"pre_auth_key"`
	}
	readSample(t, "control_preauthkey_created.json", &created)
	if created.Key.Key == "" || created.Key.KeyPrefix == "" {
		t.Errorf("created: %+v", created.Key)
	}
	var keys struct{ Items []APIKey }
	readSample(t, "control_apikeys.json", &keys)
	if !keys.Items[1].Expired || keys.Items[0].DisplayPrefix != "k3x9q2mzt7***" || keys.Items[0].Key != "" {
		t.Errorf("apikeys: %+v", keys.Items)
	}
	var pol Policy
	readSample(t, "control_policy.json", &pol)
	if pol.Stored || pol.Policy != "" || pol.UpdatedAt != nil {
		t.Errorf("policy: %+v", pol)
	}
}
