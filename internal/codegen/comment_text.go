package codegen

import (
	"strconv"
	"unicode/utf8"
)

// commentText is how text that comes from the database, a template or
// the config is written into a `//` comment of generated code. A quoted
// SQL identifier may contain any character, a line break included, and
// a line break ends the comment: the rest of the name would be Go code
// of the generated package. Text made only of printable characters is
// written as it is; anything else (line breaks, other control
// characters, U+2028/U+2029, a byte order mark, invalid UTF-8) is
// written as a Go string literal, which is one line of printable
// characters. Text written into a string literal uses %q instead.
func commentText(s string) string {
	if !utf8.ValidString(s) {
		return strconv.Quote(s)
	}
	for _, r := range s {
		if !strconv.IsPrint(r) {
			return strconv.Quote(s)
		}
	}
	return s
}
