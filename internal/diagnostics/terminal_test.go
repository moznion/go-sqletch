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
		{"x\n::error::y\n", `x\n::error::y\n`, "x\n\\x3a:error::y\n", "x\n    | ::error::y"},
		// A CI runner drops the blanks before a command.
		{"::error::y", `\x3a:error::y`, `\x3a:error::y`, "::error::y"},
		{"\u00a0 ::error x=1::y", "\u00a0 \\x3a:error x=1::y", "\u00a0 \\x3a:error x=1::y", "\u00a0 ::error x=1::y"},
		{"a\r\n\t::error::y", `a\r\n\t::error::y`, "a\r\n\t\\x3a:error::y", "a\n    | \t::error::y"},
		// A cast at the start of a line of SQL is no command: nothing
		// after it closes one. A name can be followed by other text.
		{"  ::text\n  ::int", `  \x3a:text\n  ::int`, "  ::text\n  ::int", "  ::text\n    |   ::int"},
		{"a ::b::c :::d", "a ::b::c :::d", "a ::b::c :::d", "a ::b::c :::d"},
		// This form is a command wherever it stands.
		{"a ##[error]b ###[x ##vso[y", `a \x23#[error]b #\x23#[x \x23#vso[y`, `a \x23#[error]b #\x23#[x \x23#vso[y`, `a \x23#[error]b #\x23#[x \x23#vso[y`},
		{"a ## b #[c] ##", "a ## b #[c] ##", "a ## b #[c] ##", "a ## b #[c] ##"},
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

	// The excerpt follows the line number, so only the form that counts
	// anywhere is escaped there, also where the span cuts it.
	src = []byte("::error::a ##[error]b\n")
	got := Errorf(CodeScopeViolation, Span{File: "::q::.sql", Start: 12, End: 14}, "m").RenderExcerpt(src)
	if want := `\x3a:q::.sql:1:13: error[SQLETCH115]: m` + "\n  |\n" + `1 | ::error::a \x23#[error]b` + "\n  |                ^^"; got != want {
		t.Errorf("RenderExcerpt:\n%s\nwant:\n%s", got, want)
	}

	// A long line is shown in part; the part is escaped as well.
	long := []byte(strings.Repeat("\x1b", 400) + "BAD" + strings.Repeat("\x9b", 400) + "\n")
	got = Errorf(CodeScopeViolation, Span{File: "q.sql", Start: 400, End: 403}, "m").RenderExcerpt(long)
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

// A span can begin or end inside a character: many diagnostics mark one
// byte. The character is shown, and the caret covers it.
func TestRenderExcerpt_SpanInsideACharacter(t *testing.T) {
	for _, pad := range []string{"", strings.Repeat("語", 200)} { // the whole line, and a part of it
		src := []byte(pad + "a日本b\xe6\x97c" + pad + "\n")
		at := len(pad)
		for _, tc := range []struct {
			start, end int
			under      string
		}{
			{at + 1, at + 2, "日"},
			{at + 2, at + 3, "日"},
			{at + 3, at + 5, "日本"},
			{at, at + 2, "a日"},
			{at + 7, at + 8, "b"},
			{at + 8, at + 9, `\xe6`}, // really invalid: each byte is shown
			{at + 9, at + 10, `\x97`},
		} {
			got := Errorf(CodeScopeViolation, Span{File: "q.sql", Start: tc.start, End: tc.end}, "m").RenderExcerpt(src)
			lines := strings.Split(got, "\n")
			if !strings.Contains(lines[2], `a日本b\xe6\x97c`) {
				t.Errorf("span %d-%d: the line is shown as %q", tc.start-at, tc.end-at, lines[2])
			}
			text, mark := []rune(lines[2]), []rune(lines[3])
			n := strings.Count(lines[3], "^")
			if first := len(mark) - n; string(text[first:min(first+n, len(text))]) != tc.under {
				t.Errorf("span %d-%d: the caret is under %q, want %q", tc.start-at, tc.end-at, string(text[first:min(first+n, len(text))]), tc.under)
			}
		}
	}
}
