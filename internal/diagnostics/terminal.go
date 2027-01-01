package diagnostics

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Text that sqletch did not write reaches the terminal and CI logs: file
// names, template lines, database errors, query plans, strings of the
// committed explain and cache files. A control character in it is a
// command to the terminal (move the cursor, set the title, write the
// clipboard) and a bidirectional control shows the text in another order
// than the compiler reads it. The functions below write such characters
// visibly (`\x1b`, `\u202e`) and leave everything else as it is, so
// every output path passes foreign text through one of them (design 07
// §3). The JSON output does not: its strings are data.

// EscapeLine is for text that belongs on one line, such as a name: a
// line break and a tab are escaped too.
func EscapeLine(s string) string { return escapeControls(s, false) }

// EscapeText is for text with lines of its own, such as SQL or a query
// plan: line breaks (LF and CRLF) and tabs stay.
func EscapeText(s string) string { return escapeControls(s, true) }

// continuation starts every line after the first of a message. Without
// it the message would decide what a line of the output starts with, and
// some readers act on that (a CI runner on `::error::`).
const continuation = "\n    | "

// EscapeMessage is for a message, hint or error that may have several
// lines: as EscapeText, with each further line marked as a continuation.
func EscapeMessage(s string) string {
	s = EscapeText(strings.TrimRight(s, "\r\n"))
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", continuation)
}

func escapeControls(s string, lines bool) string {
	var b strings.Builder
	done := 0 // s[:done] is written
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		var esc string
		switch {
		case r == utf8.RuneError && size == 1:
			// Not UTF-8: 0x80-0x9f alone is a control to an 8-bit terminal.
			esc = fmt.Sprintf(`\x%02x`, s[i])
		case lines && (r == '\n' || r == '\t' || r == '\r' && strings.HasPrefix(s[i+1:], "\n")):
		case r == '\n':
			esc = `\n`
		case r == '\t':
			esc = `\t`
		case r == '\r':
			esc = `\r`
		case r < 0x20 || r == 0x7f:
			esc = fmt.Sprintf(`\x%02x`, r)
		case controlsTerminal(r):
			esc = fmt.Sprintf(`\u%04x`, r)
		}
		if esc != "" {
			b.WriteString(s[done:i])
			b.WriteString(esc)
			done = i + size
		}
		i += size
	}
	if done == 0 {
		return s
	}
	b.WriteString(s[done:])
	return b.String()
}

// controlsTerminal reports the characters beyond ASCII that act instead
// of showing: the C1 controls, the line and paragraph separators and the
// bidirectional controls.
func controlsTerminal(r rune) bool {
	switch {
	case r >= 0x80 && r <= 0x9f,
		r == 0x061c, r == 0x200e, r == 0x200f,
		r >= 0x2028 && r <= 0x202e,
		r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}
