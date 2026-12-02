package api

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// IgnoredInstanceFields は tenant が返すが portal では使わない instance の項目。
// 契約の試験（ここと fakeupstream）で、見本にあって Instance に無い項目はこれだけにする。
var IgnoredInstanceFields = []string{"approved_by", "deleted_at", "ttl_days"}

// OptionalInstanceFields は tenant が値の無いときに省く項目（見本に無くてもよい）。
var OptionalInstanceFields = []string{"active_job_type"}

// sampleInstances は testdata の見本（tenant の応答から起こしたもの）から instance を取り出す。
func sampleInstances(t *testing.T) []json.RawMessage {
	t.Helper()
	var out []json.RawMessage
	var one struct {
		Instance json.RawMessage `json:"instance"`
	}
	readJSON(t, "testdata/instance_failed.json", &one)
	out = append(out, one.Instance)
	var list List[json.RawMessage]
	readJSON(t, "testdata/instance_list.json", &list)
	return append(out, list.Items...)
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func jsonTags(v any) []string {
	var out []string
	rt := reflect.TypeOf(v)
	for i := range rt.NumField() {
		tag, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
		if tag != "" && tag != "-" {
			out = append(out, tag)
		}
	}
	sort.Strings(out)
	return out
}

// Instance の項目と tenant の応答の項目が食い違っていないか（名前の書き間違い、増えた項目の見落とし）。
func TestInstanceMatchesTenantSample(t *testing.T) {
	tags := jsonTags(Instance{})
	for _, raw := range sampleInstances(t) {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		for _, tag := range tags {
			if _, ok := m[tag]; !ok && !contains(OptionalInstanceFields, tag) {
				t.Errorf("Instance の %q が tenant の応答にありません", tag)
			}
		}
		for k := range m {
			if !contains(tags, k) && !contains(IgnoredInstanceFields, k) {
				t.Errorf("tenant の応答の %q を Instance で受け取っていません（使わないなら IgnoredInstanceFields に足す）", k)
			}
		}
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func TestInstanceDecodesTenantSample(t *testing.T) {
	raws := sampleInstances(t)
	var failed, pending, expired, queued Instance
	for _, p := range []struct {
		raw json.RawMessage
		v   *Instance
	}{{raws[0], &failed}, {raws[1], &pending}, {raws[2], &expired}, {raws[3], &queued}} {
		if err := json.Unmarshal(p.raw, p.v); err != nil {
			t.Fatal(err)
		}
	}
	if !failed.MCPEnabled || failed.MCPURL != "https://lab-tokyo.naas.iikanzi.com/mcp" || expired.MCPEnabled || expired.MCPURL != "" {
		t.Errorf("mcp: failed=%v %q expired=%v %q", failed.MCPEnabled, failed.MCPURL, expired.MCPEnabled, expired.MCPURL)
	}
	if failed.FailedJobType != JobReconfigure || failed.LastRollbackAt == nil || !failed.Extendable ||
		failed.ExtendDays != 30 || failed.ExtendWindowDays != 10 || failed.ExtendableFrom == nil ||
		!failed.ExtendableFrom.Equal(time.Date(2026, 11, 21, 3, 20, 0, 0, time.UTC)) || failed.LastError == "" {
		t.Errorf("failed: %+v", failed)
	}
	// null は空文字や nil になる
	if pending.FailedJobType != "" || pending.DeleteReason != "" || pending.ExpiresAt != nil || pending.QueuePosition != nil ||
		pending.NetboxVersion != "" || pending.RejectReason != "" {
		t.Errorf("pending: %+v", pending)
	}
	if expired.DeleteReason != DeleteReasonExpired || expired.Status != StatusDeleted {
		t.Errorf("expired: %+v", expired)
	}
	if queued.QueuePosition == nil || *queued.QueuePosition != 2 || queued.ActiveJobType != JobProvision || pending.ActiveJobType != "" {
		t.Errorf("queued: %+v", queued)
	}
}
