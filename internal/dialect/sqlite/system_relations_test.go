package sqlite_test

import (
	"testing"

	"github.com/ncruces/go-sqlite3"

	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// The pragmas that the engine reads in function form are the engine's
// relations, except those that report on the rows of tables. The bundled
// engine is asked which there are.
func TestSystemRelation_PragmasMatchEngine(t *testing.T) {
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	stmt, _, err := conn.Prepare("SELECT name FROM pragma_pragma_list")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for stmt.Step() {
		names = append(names, "pragma_"+stmt.ColumnText(0))
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	onRows := map[string]bool{"pragma_foreign_key_check": true, "pragma_integrity_check": true, "pragma_quick_check": true}
	relations := 0
	for _, name := range names {
		probe, _, err := conn.Prepare("SELECT * FROM " + name)
		want := err == nil && !onRows[name]
		if err == nil {
			_ = probe.Close()
			relations++
		}
		for _, schema := range []string{"", "main", "MAIN"} {
			if got := (sqlite.Profile{}).SystemRelation(schema, name); got != want {
				t.Errorf("SystemRelation(%q, %q) = %v, want %v (engine: %v)", schema, name, got, want, err)
			}
		}
		if (sqlite.Profile{}).SystemRelation("temp", name) {
			t.Errorf("temp.%s taken for the engine's", name)
		}
	}
	if relations < 30 {
		t.Errorf("only %d pragmas in function form: the probe does not work", relations)
	}
	// Any other name can be a TEMP view's.
	if (sqlite.Profile{}).SystemRelation("", "pragma_orders") {
		t.Error("pragma_orders taken for the engine's")
	}
}
