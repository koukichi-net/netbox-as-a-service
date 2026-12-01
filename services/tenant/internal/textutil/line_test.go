package textutil

import "testing"

func TestCleanLine(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"plain text", "plain text"},
		{"日本語の行", "日本語の行"},
		{"  indented", "  indented"},
		{"\x1b[31mred\x1b[0m text", "red text"},
		{"\x1b[1;32;40mbold\x1b[m", "bold"},
		{"\x1b[?25lhide cursor", "hide cursor"},
		{"\x1b]0;title\x07after", "after"},
		{"\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\", "link"},
		{"\x1b(Bcharset", "charset"},
		{"\x1b7save", "save"},
		{"\u009b31mc1", "c1"},
		{"a\tb", "a b"},
		{"line1\r\nline2", "line1 line2"},
		{"a\n\n\nb", "a b"},
		{"trailing\r\n", "trailing"},
		{"bell\x07 del\x7f nul\x00", "bell del nul"},
		{"next\u0085line", "nextline"},
		{"abc‮def", "abcdef"},
		{"bad\xffbyte", "bad�byte"},
		{"<script>alert(1)</script>", "<script>alert(1)</script>"},
		{"\x1b", ""},
		{"\x1b[", ""},
		{"", ""},
	} {
		if got := CleanLine(c.in); got != c.want {
			t.Errorf("CleanLine(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
