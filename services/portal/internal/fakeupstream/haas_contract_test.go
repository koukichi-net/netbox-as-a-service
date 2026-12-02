package fakeupstream

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
)

// 偽の haas-tenant の instance は、haas-design.md 5.1 の項目と、NaaS と同じく延長の項目を返す。
func TestHaaSInstanceFields(t *testing.T) {
	want := strings.Fields(`id headscale_id fqdn url owner_id owner_email owner_name status note reject_reason headscale_version
		headscale_image last_error approved_by created_at updated_at deleted_at failed_job_type queue_position expires_at extendable
		extendable_from ttl_days extend_days extend_window_days delete_reason last_rollback_at`)
	sort.Strings(want)
	h := NewHaaS(HaaSTokens{Admin: "t"}, "haas.example.test")
	h.Seed()
	for id, it := range h.Instances {
		b, _ := json.Marshal(it)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		checkActiveJobType(t, id, m)
		delete(m, "active_job_type")
		got := make([]string, 0, len(m))
		for k := range m {
			got = append(got, k)
		}
		sort.Strings(got)
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("%s:\n got  %v\n want %v", id, got, want)
		}
	}
}

func TestYAMLSubset(t *testing.T) {
	m, err := parseYAML("a: 1\nb:\n  c: [x, y]\n  d:\n    - p\n    - q\ne:\n  - name: n\n    type: A\n    value: v\nf: \"quoted # not comment\" # comment\n")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	want := `{"a":"1","b":{"c":["x","y"],"d":["p","q"]},"e":[{"name":"n","type":"A","value":"v"}],"f":"quoted # not comment"}`
	if string(b) != want {
		t.Errorf("got %s", b)
	}
}

// 偽の haas-control の応答は、裏側の応答の見本（haasapi/testdata）と同じ項目を返す。
func TestHaaSControlFieldsMatchSamples(t *testing.T) {
	sampleKeys := func(name, list string) string {
		b, err := os.ReadFile("../haasapi/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string][]map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return strings.Join(keysOf(m[list][0]), ",")
	}
	h := NewHaaS(HaaSTokens{}, "haas.example.test")
	h.Seed()
	hs := h.HS[HOffice]
	for name, v := range map[string]any{"control_users.json": hs.Users[0], "control_nodes.json": hs.Nodes[0],
		"control_preauthkeys.json": hs.PreAuthKeys[0], "control_apikeys.json": hs.APIKeys[1]} {
		b, _ := json.Marshal(v)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if got, want := strings.Join(keysOf(m), ","), sampleKeys(name, "items"); got != want {
			t.Errorf("%s:\n got  %s\n want %s", name, got, want)
		}
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
