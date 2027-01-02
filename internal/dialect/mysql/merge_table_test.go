package mysql

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
)

// The column list of the text holds every column, also those
// information_schema hides from the account; keys and constraints are none.
func TestMergeUnion_CountsColumns(t *testing.T) {
	for _, tc := range []struct {
		name, list string
		want       int
	}{
		{"one", "`a` int", 1},
		{"commas inside a column", "`a` decimal(10,2) DEFAULT '1,2',\n  `b` enum('x','y'),\n  `c` int DEFAULT (greatest(1,2))", 3},
		{"keys", "`a` int,\n  `b` int,\n  PRIMARY KEY (`a`,`b`),\n  UNIQUE KEY `u` (`a`),\n  KEY `k` (`a`,`b`),\n  FULLTEXT KEY `f` (`a`),\n  SPATIAL KEY `s` (`b`),\n  CONSTRAINT `c` CHECK ((`a` > 0))", 2},
		{"invisible", "`a` int,\n  `b` int /*!80023 INVISIBLE */", 2},
		{"bare names", "a int,\n  keyed int,\n  key k (a)", 2},
		{"names of keywords", "`key` int,\n  `primary` int", 2},
	} {
		n, _, err := mergeUnion("CREATE TABLE `m` (\n  "+tc.list+"\n) ENGINE=MRG_MyISAM UNION=(`a`)", "app")
		if err != nil || n != tc.want {
			t.Errorf("%s: %d columns, %v; want %d", tc.name, n, err, tc.want)
		}
	}
}

// mergeUnion reads the UNION list of a MERGE table from the text SHOW
// CREATE TABLE prints, and refuses a text it cannot read whole.
func TestMergeUnion(t *testing.T) {
	const head = "CREATE TABLE `m` (\n  `union` int NOT NULL COMMENT 'UNION=(`x`)',\n  KEY `id` (`union`)\n) ENGINE=MRG_MyISAM DEFAULT CHARSET=sjis"
	rel := func(s, n string) cache.RelName { return cache.RelName{Schema: s, Name: n} }
	for _, tc := range []struct {
		name, ddl string
		want      []cache.RelName
		err       bool
	}{
		{name: "two members", ddl: head + " INSERT_METHOD=LAST UNION=(`a`,`b`)", want: []cache.RelName{rel("app", "a"), rel("app", "b")}},
		{name: "another database", ddl: head + " UNION=(`other`.`a`,`b`)", want: []cache.RelName{rel("other", "a"), rel("app", "b")}},
		{name: "quoted backquote", ddl: head + " UNION=(`a``b`)", want: []cache.RelName{rel("app", "a`b")}},
		{name: "bare names", ddl: head + " UNION=(a,other.b)", want: []cache.RelName{rel("app", "a"), rel("other", "b")}},
		{name: "a comment that looks like the option", ddl: head + " UNION=(`a`) COMMENT='x\\n) UNION=(`z`)'", want: []cache.RelName{rel("app", "a")}},
		{name: "the option only in the comment", ddl: head + " COMMENT='UNION=(`z`)'"},
		{name: "no member", ddl: head},
		{name: "a line break in a member's name", ddl: head + " UNION=(`orders`,`x\n# y`)", want: []cache.RelName{rel("app", "orders"), rel("app", "x\n# y")}},
		{name: "a line break and a list in a member's name", ddl: head + " UNION=(`orders`,`x\n) UNION=(z)`)", want: []cache.RelName{rel("app", "orders"), rel("app", "x\n) UNION=(z)")}},
		{name: "parentheses, comments and defaults in the columns", ddl: "CREATE TABLE `m (` (\n  `a` decimal(10,2) DEFAULT '1)',\n  `b)` enum('UNION=(`z`)','it''s') COMMENT 'q\\'(',\n  `c` int DEFAULT (abs(-(1))),\n  KEY `k` (`a`,`b)`) /*!80000 INVISIBLE */\n) ENGINE=MRG_MyISAM UNION=(`a`)", want: []cache.RelName{rel("app", "a")}},
		{name: "an executable comment in the options", ddl: head + " /*!50100 UNION=(`a`) */", err: true},
		{name: "unterminated executable comment", ddl: "CREATE TABLE `m` (\n  `a` int /*!80000 INVISIBLE\n) UNION=(`a`)", err: true},
		{name: "no column list", ddl: "CREATE TABLE `m`", err: true},
		{name: "unterminated column list", ddl: "CREATE TABLE `m` (\n  `a` int UNION=(`x`)", err: true},
		{name: "cut off", ddl: head + " UNION=(`a`,", err: true},
		{name: "no list", ddl: head + " UNION=`a`", err: true},
		{name: "not a name", ddl: head + " UNION=(`a`,1)", err: true},
		{name: "unterminated", ddl: head + " UNION=(`a", err: true},
	} {
		_, got, err := mergeUnion(tc.ddl, "app")
		if (err != nil) != tc.err || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, %v; want %v, error %v", tc.name, got, err, tc.want, tc.err)
		}
	}
}

// Only MERGE tables and their members keep the collations of their columns:
// the catalog of any other schema has the bytes it had without them.
func TestKeepMergeCollations(t *testing.T) {
	rel := func(n string) cache.RelName { return cache.RelName{Schema: "app", Name: n} }
	catalog := func() *cache.Catalog {
		cat := &cache.Catalog{SchemaFP: "fp"}
		for _, n := range []string{"all", "member", "other"} {
			cat.Tables = append(cat.Tables, cache.Table{Schema: "app", Name: n, Cols: []cache.Column{{Name: "c", Collation: "utf8mb4_bin"}}})
		}
		return cat
	}
	cat := catalog()
	cat.SetInherits(map[cache.RelName][]cache.RelName{rel("member"): {rel("all")}})
	keepMergeCollations(cat)
	for i, want := range []string{"utf8mb4_bin", "utf8mb4_bin", ""} {
		if got := cat.Tables[i].Cols[0].Collation; got != want {
			t.Errorf("%s: %q, want %q", cat.Tables[i].Name, got, want)
		}
	}
	cat = catalog()
	keepMergeCollations(cat)
	if b, err := cache.EncodeCatalog(cat); err != nil || strings.Contains(string(b), "collation") {
		t.Errorf("a catalog without MERGE tables names a collation: %v\n%s", err, b)
	}
}

// The native builder refuses a table that does not hold its own rows: the
// catalog would call it an unrelated table.
func TestBuildCatalog_RefusesTablesOfOtherRows(t *testing.T) {
	const cols = "CREATE TABLE a (id INT NOT NULL) ENGINE=MyISAM;\nCREATE TABLE m (id INT NOT NULL) "
	for _, opt := range []string{
		"ENGINE=MERGE UNION=(a)", "ENGINE=MRG_MyISAM UNION=(a)", "engine = merge", "ENGINE='MERGE'",
		"UNION=(a)", "ENGINE=FEDERATED CONNECTION='mysql://h/d/t'", "ENGINE=InnoDB UNION=(a)", "ENGINE=EXAMPLE",
		"CONNECTION='mysql://h/d/t'", "CONNECTION 'srv/t'", "COMMENT='x', CONNECTION='mysql://h/d/t'", "ENGINE=InnoDB CONNECTION='srv'",
		"/*!50100 UNION=(a) */", "/*!50100 CONNECTION='srv/t' */", "/*!50100 ENGINE=MERGE */",
	} {
		_, err := BuildCatalog([]cache.SchemaFile{{Path: "s.sql", Content: []byte(cols + opt + ";")}}, "8.4")
		var ue *UnsupportedDDLError
		if !errors.As(err, &ue) {
			t.Errorf("%s: want UnsupportedDDLError, got %v", opt, err)
			continue
		}
		if ue.Pos != strings.Index(cols, "CREATE TABLE m") {
			t.Errorf("%s: position %d is not the statement's", opt, ue.Pos)
		}
	}
	for _, opt := range []string{"", "ENGINE=InnoDB", "ENGINE=innodb DEFAULT CHARSET=utf8mb4 COMMENT='UNION=(a)'", "ENGINE=MyISAM", "ENGINE=MEMORY", "ENGINE=HEAP", "ENGINE=ARCHIVE"} {
		if _, err := BuildCatalog([]cache.SchemaFile{{Path: "s.sql", Content: []byte(cols + opt + ";")}}, "8.4"); err != nil {
			t.Errorf("%s: refused: %v", opt, err)
		}
	}
}
