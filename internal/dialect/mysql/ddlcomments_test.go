package mysql

import (
	"errors"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
)

// The readings themselves are judged by the server:
// TestNativeCatalogComments_MatchServer (internal/corpus, devdb).

func TestServerComments_VersionGate(t *testing.T) {
	for _, tt := range []struct {
		gate, pin   string
		runs, known bool
	}{
		{"80400", "8.4", true, true},
		{"80401", "8.4", false, false},
		{"80499", "8.4", false, false},
		{"80500", "8.4", false, true},
		{"80410", "8.4.10", true, true},
		{"80411", "8.4.10", false, true},
		{"80410", "8.4.10-debian", true, true},
		{"80000", "8", true, true},
		{"80400", "8", false, false},
		{"90000", "8", false, true},
		{"00000", "latest", false, false},
		{"80400", "8..4", false, false},
		{"80400", "8.400", false, false},
	} {
		runs, known := gateOpen(tt.gate, tt.pin)
		if runs != tt.runs || known != tt.known {
			t.Errorf("gate %s on %q = (%v, %v), want (%v, %v)", tt.gate, tt.pin, runs, known, tt.runs, tt.known)
		}
	}
}

func TestBuildCatalog_CommentsKeepOffsets(t *testing.T) {
	got, err := serverComments("s.sql", "a/*!90000 x\ny */b/*!80000\nc*/d/*T!\n*/", "8.4")
	if want := "a          \n    b        \nc  d    \n  "; err != nil || got != want {
		t.Errorf("rewritten to %q (%v), want %q", got, err, want)
	}
	ddl := "CREATE TABLE a (id INT /*!90000 x\n */ /*!80000 NOT NULL */ /*T! y */);\nALTER TABLE a ADD b INT;"
	_, err = BuildCatalog([]cache.SchemaFile{{Path: "s.sql", Content: []byte(ddl)}}, "8.4")
	ue, ok := errors.AsType[*UnsupportedDDLError](err)
	if !ok || !strings.Contains(ue.Msg, "ALTER TABLE") {
		t.Fatalf("err = %v, want the refusal of ALTER TABLE", err)
	}
	if want := strings.Index(ddl, "ALTER"); ue.Pos < want-1 || ue.Pos > want {
		t.Errorf("refusal at offset %d, want the statement at %d", ue.Pos, want)
	}
}

// A dump's session statements stay usable: they have no catalog effect
// whether the server executes them or not.
func TestBuildCatalog_DumpComments(t *testing.T) {
	cat, err := BuildCatalog([]cache.SchemaFile{{Path: "s.sql", Content: []byte(`
/*!40101 SET @OLD_CHARACTER_SET_CLIENT=@@CHARACTER_SET_CLIENT */;
/*!90000 SET @x = 1 */;
DROP TABLE IF EXISTS t;
/*!40101 SET character_set_client = utf8mb4 */;
CREATE TABLE t (id INT NOT NULL, v INT) ENGINE=InnoDB /*!80000 COMMENT='x' */;
/*!40101 SET CHARACTER_SET_CLIENT=@OLD_CHARACTER_SET_CLIENT */;
`)}}, "8.4")
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Tables) != 1 || !col(t, cat, "t", "id").NotNull || col(t, cat, "t", "v").NotNull {
		t.Errorf("catalog = %+v", cat.Tables)
	}
}

func TestBuildCatalog_RefusesUncertainComments(t *testing.T) {
	for _, tt := range []struct{ name, comment, want string }{
		{"gate inside the pinned range", "/*!80410 NOT NULL */", "server_version"},
		{"six digits", "/*!080000 NOT NULL */", "five digits"},
		{"four digits", "/*!8000 NOT NULL */", "five digits"},
		{"nested executable", "/*!80000 NOT /*!80000 NULL */ */", "inside another"},
		{"nested in a skipped one", "/*!90000 NOT /* x */ NULL */", "a comment inside"},
		{"two dashes before a TiDB comment", "DEFAULT (1--/*T! */2)", "two dashes"},
		{"two dashes before an executed one", "DEFAULT (1--/*!80000 2*/)", "two dashes"},
		{"two dashes before a skipped one", "DEFAULT (1--/*!90000 2*/2)", "two dashes"},
		{"two dashes before the end", "DEFAULT (/*!80000 1--*/2)", "two dashes"},
		{"executed, no end", "/*!80000 NOT NULL", "unterminated"},
		{"skipped, no end", "/*!90000 NOT NULL", "unterminated"},
		{"TiDB, no end", "/*T! NOT NULL", "unterminated"},
		// The parser takes --<A0> for a comment opener.
		{"behind text the lexer refuses", "DEFAULT 1 --\xa0 \n /*!90000 NOT NULL */", "unparsable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ddl := "CREATE TABLE t (v INT " + tt.comment + ")"
			_, err := BuildCatalog([]cache.SchemaFile{{Path: "s.sql", Content: []byte(ddl)}}, "8.4")
			ue, ok := errors.AsType[*UnsupportedDDLError](err)
			if !ok || !strings.Contains(ue.Msg, tt.want) || ue.File != "s.sql" {
				t.Fatalf("err = %v, want a refusal naming %q", err, tt.want)
			}
		})
	}
}

// Spaces behind two dashes would open a line comment, and the statements
// after it would be missing from the catalog without a word.
func TestBuildCatalog_CommentBehindDashes(t *testing.T) {
	ddl := "SET @x=1--/*T! */2; CREATE TABLE t (id INT);"
	cat, err := BuildCatalog([]cache.SchemaFile{{Path: "s.sql", Content: []byte(ddl)}}, "8.4")
	if err == nil {
		t.Fatalf("accepted with the tables %+v", cat.Tables)
	}
	// One dash, and dashes that end a comment or a string, are no such case.
	for _, pre := range []string{"SET @x=1-/*T! */2;", "SET @x=1 -- a --\n/*T! */;", "SET @x='--'/*T! */;", "/* --*//*T! */"} {
		cat, err := BuildCatalog([]cache.SchemaFile{{Path: "s.sql", Content: []byte(pre + " CREATE TABLE t (id INT);")}}, "8.4")
		if err != nil || len(cat.Tables) != 1 {
			t.Errorf("%q: catalog %+v, err %v", pre, cat, err)
		}
	}
}

// The closing marker ends an executed comment wherever it stands, behind
// an operator too.
func TestBuildCatalog_ExecutedCommentEndsBehindOperator(t *testing.T) {
	for _, set := range []string{"SET @x=1 /*!80000 +*/ 2;", "SET @x=1 /*!80000 **/ 2;", "SET @x=1 /*!80000 <=*/ 2;"} {
		ddl := set + " CREATE TABLE t (id INT);"
		cat, err := BuildCatalog([]cache.SchemaFile{{Path: "s.sql", Content: []byte(ddl)}}, "8.4")
		if err != nil || len(cat.Tables) != 1 {
			t.Errorf("%q: catalog %+v, err %v", set, cat, err)
		}
	}
}
