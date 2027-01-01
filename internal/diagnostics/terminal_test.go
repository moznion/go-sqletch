package diagnostics

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestEscape(t *testing.T) {
	for _, tc := range []struct{ in, line, text, message string }{
		{"plain", "plain", "plain", "plain"},
		{"\x1b]52;c;eA==\x07", `\x1b]52;c;eA==\x07`, `\x1b]52;c;eA==\x07`, `\x1b]52;c;eA==\x07`},
		{"a\x00b\x7fc\bd", `a\x00b\x7fc\x08d`, `a\x00b\x7fc\x08d`, `a\x00b\x7fc\x08d`},
		{"csi \u009b31m nel \u0085", `csi \u009b31m nel \u0085`, `csi \u009b31m nel \u0085`, `csi \u009b31m nel \u0085`},
		{"bidi \u202e\u2066\u200f\u061c", `bidi \u202e\u2066\u200f\u061c`, `bidi \u202e\u2066\u200f\u061c`, `bidi \u202e\u2066\u200f\u061c`},
		{"sep \u2028.", `sep \u2028.`, `sep \u2028.`, `sep \u2028.`},
		{"raw \x9b\xff!", `raw \x9b\xff!`, `raw \x9b\xff!`, `raw \x9b\xff!`},
		{"a\n\tb", `a\n\tb`, "a\n\tb", "a\n    | \tb"},
		{"a\r\nb", `a\r\nb`, "a\r\nb", "a\n    | b"},
		{"over\rwrite\r", `over\rwrite\r`, `over\rwrite\r`, `over\rwrite`},
		{"x\n::error::y\n", `x\n::error::y\n`, "x\n::error::y\n", "x\n    | ::error::y"},
		// Shown as they are: other scripts, wide blanks, joined emoji, a
		// replacement character that is really in the text.
		{"日本語\u3000é 👩\u200d💻 \ufffd \u00a0", "日本語\u3000é 👩\u200d💻 \ufffd \u00a0", "日本語\u3000é 👩\u200d💻 \ufffd \u00a0", "日本語\u3000é 👩\u200d💻 \ufffd \u00a0"},
	} {
		if got := EscapeLine(tc.in); got != tc.line {
			t.Errorf("EscapeLine(%q) = %q, want %q", tc.in, got, tc.line)
		}
		if got := EscapeText(tc.in); got != tc.text {
			t.Errorf("EscapeText(%q) = %q, want %q", tc.in, got, tc.text)
		}
		if got := EscapeMessage(tc.in); got != tc.message {
			t.Errorf("EscapeMessage(%q) = %q, want %q", tc.in, got, tc.message)
		}
	}
}

// The standard library's tables are the second opinion on the set: no
// control and no bidirectional control of Unicode passes.
func TestEscape_CoversUnicodeControls(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		acts := unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Bidi_Control, r) ||
			unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
		if shown := EscapeLine(string(r)) == string(r); shown == acts {
			t.Errorf("U+%04X: shown as it is = %v, want %v", r, shown, !acts)
		}
	}
}

// The diagnostic renderer escapes the file name, the message, the hint
// and the source line, and keeps the caret under the text it points at.
func TestRender_EscapesForeignText(t *testing.T) {
	src := []byte("SELECT 1 /* \x1b[2J */ AND bad\x07col = 1;\r\nFROM t;\r\n")
	start := strings.Index(string(src), "bad")
	d := Errorf(CodeScopeViolation, Span{File: "q\n\x1b[1m.sql", Start: start, End: start + len("bad\x07col")}, "%s", "no \u202ecol\n::error::x").
		WithHint("%s", "drop\x1b it")
	head := `q\n\x1b[1m.sql:1:` + "25: error[SQLETCH115]: no \\u202ecol\n    | ::error::x"
	want := head + "\n" +
		"  |\n" +
		`1 | SELECT 1 /* \x1b[2J */ AND bad\x07col = 1;` + "\n" +
		"  |                            ^^^^^^^^^^\n" +
		`help: drop\x1b it`
	if got := d.RenderExcerpt(src); got != want {
		t.Errorf("RenderExcerpt:\n%q\nwant:\n%q", got, want)
	}
	if got, want := d.Render(src), head+"\n"+`help: drop\x1b it`; got != want {
		t.Errorf("Render:\n%q\nwant:\n%q", got, want)
	}

	// A long line is shown in part; the part is escaped as well.
	long := []byte(strings.Repeat("\x1b", 400) + "BAD" + strings.Repeat("\x9b", 400) + "\n")
	got := Errorf(CodeScopeViolation, Span{File: "q.sql", Start: 400, End: 403}, "m").RenderExcerpt(long)
	if strings.ContainsAny(got, "\x1b") || !utf8.ValidString(got) {
		t.Errorf("the windowed excerpt holds a raw control character: %q", got)
	}
	lines := strings.Split(got, "\n")
	if at, caret := strings.Index(lines[2], "BAD"), strings.Index(lines[3], "^^^"); at < 0 || len([]rune(lines[2][:at])) != caret {
		t.Errorf("the caret is not under BAD:\n%s", got)
	}
}

// A span on or over the CR of a CRLF line end.
func TestRenderExcerpt_CRLF(t *testing.T) {
	src := []byte("SELECT x\r\nFROM t\r\n")
	for _, sp := range []Span{{File: "q", Start: 7, End: 8}, {File: "q", Start: 7, End: 9}, {File: "q", Start: 7, End: 10}} {
		got := Errorf(CodeScopeViolation, sp, "m").RenderExcerpt(src)
		if !strings.Contains(got, "1 | SELECT x\n  |        ^") || strings.Contains(got, "^^") {
			t.Errorf("span %d-%d:\n%q", sp.Start, sp.End, got)
		}
	}
	if got := Errorf(CodeScopeViolation, Span{File: "q", Start: 8, End: 9}, "m").RenderExcerpt(src); !strings.Contains(got, "1 | SELECT x\n  |         ^") {
		t.Errorf("span on the CR:\n%q", got)
	}
}
