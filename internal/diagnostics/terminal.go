package diagnostics

import (
	"fmt"
	"strings"
	"unicode"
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
// §3). In the JSON output the strings are data: EscapeJSON writes the same
// characters as JSON escapes, so that they decode to the original text.
//
// A CI runner reads commands from the same output: GitHub's takes a line
// for one when `::name …::` follows nothing but blanks, and `##[name]`
// anywhere in a line; Azure Pipelines has `##vso[`. The first character
// of these is written as `\x3a` or `\x23`.

// EscapeLine is for text that belongs on one line, such as a name: a
// line break and a tab are escaped too. A name can be the first text of
// an output line with more behind it, so a `::` at its start is escaped
// whatever follows.
func EscapeLine(s string) string { return escapeControls(s, asName) }

// EscapeText is for text with lines of its own, such as SQL or a query
// plan: line breaks (LF and CRLF) and tabs stay. So does a `::` at the
// start of a line that no second one follows, such as a cast.
func EscapeText(s string) string { return escapeControls(s, asLines) }

// continuation starts every line after the first of a message. It marks
// them, and keeps a `::` in the message from starting an output line.
const continuation = "\n    | "

// EscapeMessage is for a message, hint or error that may have several
// lines and follows other text: line breaks and tabs stay, with each
// further line marked as a continuation.
func EscapeMessage(s string) string {
	s = escapeControls(strings.TrimRight(s, "\r\n"), behindText)
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", continuation)
}

type escapeMode int

const (
	asName     escapeMode = iota // EscapeLine
	asLines                      // EscapeText
	behindText                   // no line of s starts an output line
)

// escapeControls escapes s. Each pos is an offset in s at which a
// character starts (or len(s)); it becomes that character's offset in
// the result.
func escapeControls(s string, mode escapeMode, pos ...*int) string {
	lines := mode != asName
	from := make([]int, len(pos))
	for k, p := range pos {
		from[k] = *p
	}
	var b strings.Builder
	done := 0         // s[:done] is written
	lineStart := true // only blanks since the line began
	for i := 0; i < len(s); {
		for k, at := range from {
			if at == i {
				*pos[k] = b.Len() + i - done
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		var esc string
		switch {
		case r == ':' && lineStart && startsCommand(s[i:], mode):
			esc = `\x3a`
		case r == '#' && startsBracketCommand(s[i:]):
			esc = `\x23`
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
		case !controlsTerminal(r):
		case r < 0x80:
			esc = fmt.Sprintf(`\x%02x`, r)
		default:
			esc = fmt.Sprintf(`\u%04x`, r)
		}
		lineStart = esc == "" && (r == '\n' || lineStart && unicode.IsSpace(r)) //nolint:forbidigo // the blanks a runner drops are Unicode's, no engine reads this
		if esc != "" {
			b.WriteString(s[done:i])
			b.WriteString(esc)
			done = i + size
		}
		i += size
	}
	for k, at := range from {
		if at == len(s) {
			*pos[k] = b.Len() + len(s) - done
		}
	}
	if done == 0 {
		return s
	}
	b.WriteString(s[done:])
	return b.String()
}

// startsBracketCommand reports that s begins with a command of the form
// that counts anywhere in a line.
func startsBracketCommand(s string) bool {
	return strings.HasPrefix(s, "##[") || strings.HasPrefix(s, "##vso[")
}

// startsCommand reports that s, the rest of a text from its first
// non-blank on, can be read as `::name …::`.
func startsCommand(s string, mode escapeMode) bool {
	rest, ok := strings.CutPrefix(s, "::")
	if !ok || mode == behindText {
		return false
	}
	line, _, _ := strings.Cut(rest, "\n")
	return mode == asName || strings.Contains(line, "::")
}

// EscapeJSON writes the characters of controlsTerminal and the first one
// of a `##[` command in marshaled, unindented JSON as `\u` escapes.
// Outside its strings such JSON holds none of them, and encoding/json has
// escaped those below 0x20 already. An object starts its line with `{`,
// so a `::` is no command there.
func EscapeJSON(enc []byte) []byte {
	var out []byte
	done := 0 // enc[:done] is in out
	for i := 0; i < len(enc); {
		r, size := utf8.DecodeRune(enc[i:])
		if controlsTerminal(r) || r == '#' && startsBracketCommand(string(enc[i:min(i+6, len(enc))])) {
			out = append(out, enc[done:i]...)
			out = fmt.Appendf(out, `\u%04x`, r)
			done = i + size
		}
		i += size
	}
	if done == 0 {
		return enc
	}
	return append(out, enc[done:]...)
}

// controlsTerminal reports the characters that act instead of showing:
// the C0 and C1 controls, DEL, the line and paragraph separators and the
// bidirectional controls. It is the one definition of the set.
func controlsTerminal(r rune) bool {
	switch {
	case r < 0x20,
		r >= 0x7f && r <= 0x9f,
		r == 0x061c, r == 0x200e, r == 0x200f,
		r >= 0x2028 && r <= 0x202e,
		r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}
