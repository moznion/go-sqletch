package nullability

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/template"
)

// A MySQL catalog records the members of a MERGE table as inheriting from
// it. A member of another database is not in the catalog, which on
// PostgreSQL means a foreign table. MySQL enforces NOT NULL in every
// member (ER_WRONG_MRG_TABLE otherwise), so the column stays non-null.
func TestAnalyze_MySQLMergeTableKeepsNotNull(t *testing.T) {
	app := func(n string) cache.RelName { return cache.RelName{Schema: "app", Name: n} }
	c := &cache.Catalog{Tables: []cache.Table{{Schema: "app", Name: "all_logs", OID: 1,
		Cols: []cache.Column{{Name: "x", Att: 1, NotNull: true}}}}}
	c.SetInherits(map[cache.RelName][]cache.RelName{{Schema: "other", Name: "logs"}: {app("all_logs")}})
	f, diags := template.NewScanner(mysql.Profile{}).ScanFile("t.sql", []byte("-- name: Q :many\nSELECT a.x FROM all_logs AS a;\n"))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	rs, err := ast.Renderings(mysql.Profile{}, f.Queries[0])
	if err != nil {
		t.Fatal(err)
	}
	tree, err := mysql.Frontend{}.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	v := AnalyzeVerdicts(mysql.Profile{}, tree, rs[0], dialect.Desc{Columns: []dialect.ColumnDesc{col("x", 1, 1)}}, c, nil)
	if len(v) != 1 || v[0].Nullable {
		t.Errorf("all_logs.x: %+v, want non-null", v)
	}
}
