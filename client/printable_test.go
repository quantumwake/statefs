package client

import "testing"

func TestPrintable(t *testing.T) {
	for in, want := range map[string]string{
		"":                             "",
		`{"error":"it's used \ gone"}`: `{"error":"it's used \ gone"}`,
		"Zoë 日本 · ok":                  "Zoë 日本 · ok",
		"a\nenrolled: b":               `a\nenrolled: b`,
		"a\x1b[2Jb":                    `a\x1b[2Jb`,
		"\x1b]0;title\x07":             `\x1b]0;title\a`,
		"a\u202eb":                     `a\u202eb`,
		"a\u009bb":                     `a\u009bb`,
		"a\x9bb":                       `a�b`,
		"a\r\tb":                       `a\r\tb`,
	} {
		if got := Printable(in); got != want {
			t.Errorf("Printable(%q) = %q, want %q", in, got, want)
		}
	}
}
