package ulid

import (
	"strings"
	"testing"
	"time"
)

func TestULID(t *testing.T) {
	a := At(time.UnixMilli(1_700_000_000_000))
	b := At(time.UnixMilli(1_700_000_000_001))
	if len(a) != 26 || strings.Trim(a, alphabet) != "" {
		t.Fatalf("形式: %q", a)
	}
	if a[:10] >= b[:10] {
		t.Fatalf("時刻の順に並ばない: %s %s", a, b)
	}
	// 既知の値：時刻部 1700000000000 ms は "01HF7YAT00"
	if a[:10] != "01HF7YAT00" {
		t.Fatalf("時刻部: %s", a[:10])
	}
	if New() == New() {
		t.Fatal("重複")
	}
}

func TestValid(t *testing.T) {
	for i := 0; i < 100; i++ {
		if id := New(); !Valid(id) {
			t.Fatalf("%q", id)
		}
	}
	for _, bad := range []string{"", "01jabcdefghjkmnpqrstvwxyz0", "81JABCDEFGHJKMNPQRSTVWXYZ0", "01JABCDEFGHJKMNPQRSTVWXYZ", "01JABCDEFGHJKMNPQRSTVWXYZI", "../../etc/passwd/aaaaaaaaaa"} {
		if Valid(bad) {
			t.Errorf("%q が通った", bad)
		}
	}
}
