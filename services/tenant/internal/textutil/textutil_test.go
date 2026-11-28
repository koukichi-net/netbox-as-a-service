package textutil

import "testing"

func TestTruncate(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{{"あいう", 4, "あ"}, {"abc", 10, "abc"}, {"abc", 2, "ab"}, {"あ", 2, ""}, {"", 0, ""}} {
		if got := Truncate(c.in, c.n); got != c.want {
			t.Errorf("Truncate(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}
