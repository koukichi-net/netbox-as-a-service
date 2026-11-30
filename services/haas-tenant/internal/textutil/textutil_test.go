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

func TestHasControl(t *testing.T) {
	for s, want := range map[string]bool{"abc": false, "日本語": false, "a b": false, "a\nb": true, "a\tb": true, "a\x7fb": true, "a\u0085b": true, "": false} {
		if got := HasControl(s); got != want {
			t.Errorf("HasControl(%q) = %v", s, got)
		}
	}
}
