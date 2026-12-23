package client

import (
	"strconv"
	"strings"
	"unicode"
)

// Printable makes text of another machine safe to show in a terminal. A
// server's words can hold control characters, which move the cursor or
// change the title, and marks that turn the direction of the text. Each
// such character becomes its escape (\n, \x1b, \u202e), on the same line.
func Printable(s string) string {
	if strings.IndexFunc(s, hidden) < 0 {
		return s
	}

	var b strings.Builder
	for _, r := range s {
		if !hidden(r) {
			b.WriteRune(r)
			continue
		}

		b.WriteString(strings.Trim(strconv.QuoteRune(r), "'"))
	}

	return b.String()
}

func hidden(r rune) bool { return r == unicode.ReplacementChar || !unicode.IsPrint(r) }
