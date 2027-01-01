package sqlite

import (
	"strings"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// The bundled engine decides which bytes separate tokens: every short
// string over its whitespace bytes, their neighbours and U+FEFF (white
// space at a token start, an identifier character inside one) is put
// between FROM and a table name. Where the engine prepares the statement
// the profile must read FROM, trivia, and that table name.
func TestLexer_WhitespaceMatchesSQLite(t *testing.T) {
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Exec("CREATE TABLE t (a INTEGER)"); err != nil {
		t.Fatal(err)
	}
	parts := []string{" ", "\t", "\n", "\v", "\f", "\r", "\ufeff", "\u00a0", "\u0085", "\x00", "\x1c", "/**/"}
	prepared := 0
	check := func(sep string) {
		sql := "SELECT a FROM" + sep + "t WHERE a = 1"
		stmt, _, err := conn.Prepare(sql)
		runs := err == nil
		if runs {
			_ = stmt.Close()
			prepared++
		}
		var names []string
		src := []byte(sql)
		for pos := 0; ; {
			tok, err := (Profile{}).NextToken(src, pos)
			if err != nil {
				t.Fatalf("%q: %v", sql, err)
			}
			if tok.Kind == dialect.KindEOF {
				break
			}
			switch tok.Kind {
			case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			default:
				names = append(names, tok.Text)
			}
			pos = tok.End
		}
		same := strings.Join(names, " ") == "SELECT a FROM t WHERE a = 1"
		if runs != same {
			t.Errorf("%q: the engine reads table t = %v, the profile = %v (%q)", sql, runs, same, names)
		}
		if !runs {
			return
		}
		tree, err := Frontend{}.Parse(sql)
		if err != nil {
			t.Errorf("%q: the frontend refuses what the engine runs: %v", sql, err)
			return
		}
		rels := tree.Relations()
		if want := strings.Index(sql, "t WHERE"); len(rels) != 1 || rels[0].Table != "t" || rels[0].Loc != want {
			t.Errorf("%q: relations = %+v, want t at %d", sql, rels, want)
		}
	}
	var gen func(prefix string, left int)
	gen = func(prefix string, left int) {
		if prefix != "" {
			check(prefix)
		}
		if left == 0 {
			return
		}
		for _, p := range parts {
			gen(prefix+p, left-1)
		}
	}
	gen("", 3)
	if prepared < 100 {
		t.Fatalf("the engine prepared only %d statements: the test checks too little", prepared)
	}
}

// Inside a name U+FEFF is an identifier character like every other byte
// above 0x7F.
func TestLexer_ByteOrderMarkInsideIdentifier(t *testing.T) {
	got := kindsOf(lexAll(t, "a\ufeffb x\ufeff \ufeff\ufeffc"))
	want := []string{"a\ufeffb", "x\ufeff", "c"}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %q", got, want)
	}
	for i, w := range want {
		if got[i].Kind != dialect.KindIdent || got[i].Text != w {
			t.Errorf("token %d = (%v, %q), want identifier %q", i, got[i].Kind, got[i].Text, w)
		}
	}
}

// The RIGHT/FULL JOIN refusal reads the same white space: with any of it
// between the two words the engine runs the join.
func TestFrontend_FullJoinRefusedAcrossWhitespace(t *testing.T) {
	for _, sep := range []string{" ", "\f", " \v", "\ufeff", "\n\ufeff"} {
		for _, kw := range []string{"FULL", "RIGHT"} {
			if sep == "\ufeff" {
				kw += " " // U+FEFF directly after a word belongs to the word
			}
			sql := "SELECT * FROM a " + kw + sep + "JOIN b ON a.x = b.x"
			if _, err := (Frontend{}).Parse(sql); err == nil {
				t.Errorf("%q: accepted", sql)
			}
		}
	}
}
