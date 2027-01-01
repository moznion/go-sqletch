package mysql

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// serverComments rewrites the comments of a schema file that the TiDB
// parser and the server read differently, so that the parser sees what
// a server of the pinned version executes:
//
//   - `/*! … */`, and `/*!NNNNN … */` with a version the server has
//     reached, are SQL: only the markers go.
//   - `/*!NNNNN … */` with a later version, and `/*T! … */`, are
//     comments: everything goes. The parser would execute both.
//
// What goes is replaced by spaces, so offsets stay those of the file. A
// form whose reading is not certain is refused.
func serverComments(file, content, serverVersion string) (string, error) {
	src := []byte(content)
	out := bytes.Clone(src)
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	refuse := func(pos int, format string, args ...any) (string, error) {
		return "", &UnsupportedDDLError{File: file, Pos: pos, Msg: fmt.Sprintf(format, args...)}
	}
	open := -1 // start of the executed comment around pos
	for pos := 0; ; {
		rest := src[pos:]
		closes := open >= 0 && bytes.HasPrefix(rest, []byte("*/"))
		if (closes || TiDBCommentAt(src, pos) || bytes.HasPrefix(rest, []byte("/*!"))) &&
			bytes.HasSuffix(src[:pos], []byte("--")) {
			// The spaces would make the dashes open a line comment.
			return refuse(pos, "a comment directly behind two dashes")
		}
		switch {
		case closes:
			blank(pos, pos+2)
			open = -1
			pos += 2
			continue
		case TiDBCommentAt(src, pos):
			end := bytes.Index(rest, []byte("*/"))
			if end < 0 {
				return refuse(pos, "unterminated comment")
			}
			blank(pos, pos+end+2)
			pos += end + 2
			continue
		case bytes.HasPrefix(rest, []byte("/*!")):
			if open >= 0 {
				return refuse(pos, "an executable comment inside another one")
			}
			digits := 0
			for 3+digits < len(rest) && isDigit(rest[3+digits]) {
				digits++
			}
			gate := string(rest[3 : 3+digits])
			runs, known := true, true
			switch {
			case digits == 5:
				runs, known = gateOpen(gate, serverVersion)
			case digits != 0:
				return refuse(pos, "the executable comment /*!%s: a version is written with five digits", gate)
			}
			if !known {
				return refuse(pos, "the executable comment /*!%s: server_version %q does not say whether the server executes it (write the full version, or remove the comment)", gate, serverVersion)
			}
			if runs {
				open = pos
				blank(pos, pos+3+digits)
				pos += 3 + digits
				continue
			}
			end := bytes.Index(rest, []byte("*/"))
			if end < 0 {
				return refuse(pos, "unterminated comment")
			}
			if bytes.Contains(rest[3:end], []byte("/*")) {
				return refuse(pos, "a comment inside the executable comment /*!%s, which the server skips", gate)
			}
			blank(pos, pos+end+2)
			pos += end + 2
			continue
		}
		tok, err := Profile{}.NextToken(src, pos)
		if err != nil {
			if open < 0 && !bytes.Contains(rest, []byte("/*!")) && !bytes.Contains(rest, []byte("/*T!")) {
				return string(out), nil // nothing left to rewrite: the parser judges the text
			}
			return refuse(pos, "unparsable schema statement: %s", err)
		}
		if tok.Kind == dialect.KindEOF {
			if open >= 0 {
				return refuse(open, "unterminated executable comment")
			}
			return string(out), nil
		}
		pos = tok.End
		if open >= 0 && tok.Kind == dialect.KindOperator {
			// The profile reads `+*/` as one operator.
			if end := strings.Index(tok.Text, "*/"); end >= 0 {
				pos = tok.Start + end
			}
		}
	}
}

// gateOpen reports whether a server of the pinned version executes a
// comment with the five-digit version gate. A pin may leave components
// out (`8.4`); known is false when the servers it allows differ.
func gateOpen(gate, pin string) (runs, known bool) {
	want, err := strconv.Atoi(gate)
	if err != nil {
		return false, false
	}
	end := 0
	for end < len(pin) && (pin[end] == '.' || isDigit(pin[end])) {
		end++
	}
	parts := strings.Split(strings.TrimRight(pin[:end], "."), ".")
	low, high := 0, 0
	for i, weight := range []int{10000, 100, 1} {
		if i >= len(parts) {
			high += 99 * weight
			continue
		}
		n, err := strconv.Atoi(parts[i])
		if err != nil || n > 99 {
			return false, false
		}
		low += n * weight
		high += n * weight
	}
	switch {
	case want <= low:
		return true, true
	case want > high:
		return false, true
	}
	return false, false
}
