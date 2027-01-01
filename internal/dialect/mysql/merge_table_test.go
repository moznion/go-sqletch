package mysql

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
)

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
		{name: "cut off", ddl: head + " UNION=(`a`,", err: true},
		{name: "no list", ddl: head + " UNION=`a`", err: true},
		{name: "not a name", ddl: head + " UNION=(`a`,1)", err: true},
		{name: "unterminated", ddl: head + " UNION=(`a", err: true},
	} {
		got, err := mergeUnion(tc.ddl, "app")
		if (err != nil) != tc.err || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, %v; want %v, error %v", tc.name, got, err, tc.want, tc.err)
		}
	}
}

// The native builder refuses a table that does not hold its own rows: the
// catalog would call it an unrelated table.
func TestBuildCatalog_RefusesTablesOfOtherRows(t *testing.T) {
	const cols = "CREATE TABLE a (id INT NOT NULL) ENGINE=MyISAM;\nCREATE TABLE m (id INT NOT NULL) "
	for _, opt := range []string{
		"ENGINE=MERGE UNION=(a)", "ENGINE=MRG_MyISAM UNION=(a)", "engine = merge", "ENGINE='MERGE'",
		"UNION=(a)", "ENGINE=FEDERATED CONNECTION='mysql://h/d/t'", "ENGINE=InnoDB UNION=(a)", "ENGINE=EXAMPLE",
	} {
		_, err := BuildCatalog([]cache.SchemaFile{{Path: "s.sql", Content: []byte(cols + opt + ";")}})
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
		if _, err := BuildCatalog([]cache.SchemaFile{{Path: "s.sql", Content: []byte(cols + opt + ";")}}); err != nil {
			t.Errorf("%s: refused: %v", opt, err)
		}
	}
}
