package cache

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func viewCatalog() *Catalog {
	return &Catalog{Tables: []Table{
		{Schema: "s", Name: "orders", OID: 1},
		{Schema: "s", Name: "acc", OID: 2},
		{Schema: "s", Name: "v1", OID: 3, IsView: true},
		{Schema: "s", Name: "v2", OID: 4, IsView: true},
		{Schema: "s", Name: "v3", OID: 5, IsView: true},
		{Schema: "s", Name: "v4", OID: 6, IsView: true},
	}}
}

func TestSetViewReads_ClosureThroughViews(t *testing.T) {
	c := viewCatalog()
	c.SetViewReads(map[uint32][]RelName{
		3: {{"s", "orders"}},
		4: {{"s", "v1"}, {"s", "acc"}},
		5: {{"s", "v4"}}, // v3 and v4 name each other
		6: {{"s", "v3"}, {"other", "t"}},
	}, nil)
	if !c.ViewReads {
		t.Fatal("ViewReads not set")
	}
	want := map[string][]RelName{
		"v1": {{"s", "orders"}},
		"v2": {{"s", "acc"}, {"s", "orders"}, {"s", "v1"}},
		"v3": {{"other", "t"}, {"s", "v3"}, {"s", "v4"}},
		"v4": {{"other", "t"}, {"s", "v3"}, {"s", "v4"}},
	}
	for _, tbl := range c.Tables {
		if w, ok := want[tbl.Name]; ok {
			if !reflect.DeepEqual(tbl.Reads, w) {
				t.Errorf("%s reads %v, want %v", tbl.Name, tbl.Reads, w)
			}
		} else if tbl.Reads != nil || tbl.ReadsUnknown {
			t.Errorf("base table %s carries view data", tbl.Name)
		}
	}
}

func TestSetViewReads_UnknownPropagates(t *testing.T) {
	c := viewCatalog()
	c.SetViewReads(map[uint32][]RelName{4: {{"s", "v1"}}, 5: {{"s", "acc"}}}, map[uint32]bool{3: true})
	got := map[string]bool{}
	for _, tbl := range c.Tables {
		got[tbl.Name] = tbl.ReadsUnknown
	}
	if !got["v1"] || !got["v2"] || got["v3"] || got["v4"] {
		t.Errorf("unknown = %v, want v1 and v2 only", got)
	}
}

// A catalog without views must keep its bytes: the committed caches of
// every view-free project stay valid.
func TestSetViewReads_ViewFreeCatalogUnchanged(t *testing.T) {
	c := &Catalog{Tables: []Table{{Schema: "s", Name: "orders", OID: 1, Cols: []Column{}}}}
	before, _ := json.Marshal(c)
	c.SetViewReads(nil, nil)
	after, _ := json.Marshal(c)
	if string(before) != string(after) || strings.Contains(string(after), "view_reads") {
		t.Errorf("view-free catalog changed:\n%s\n%s", before, after)
	}
}

func TestSetInherits_SortedEdgesAndClosure(t *testing.T) {
	pub := func(n string) RelName { return RelName{Schema: "public", Name: n} }
	c := &Catalog{Tables: []Table{
		{Schema: "public", Name: "a", OID: 1},
		{Schema: "public", Name: "b", OID: 2},
		{Schema: "public", Name: "c", OID: 3},
		{Schema: "public", Name: "d", OID: 4},
	}}
	// b inherits a; c inherits b and d (listed out of order, d twice);
	// f, which Tables does not hold, inherits c.
	c.SetInherits(map[RelName][]RelName{
		pub("c"): {pub("d"), pub("b"), pub("d")},
		pub("b"): {pub("a")},
		pub("f"): {pub("c")},
	})
	if got, want := fmt.Sprint(c.Inherits), "[{{public b} [{public a}]} {{public c} [{public b} {public d}]} {{public f} [{public c}]}]"; got != want {
		t.Errorf("edges %s, want %s", got, want)
	}
	all := c.InheritedFrom()
	want := map[string]string{"b": "[{public a}]", "c": "[{public a} {public b} {public d}]", "f": "[{public a} {public b} {public c} {public d}]"}
	if len(all) != len(want) {
		t.Errorf("closure has %d relations, want %d: %v", len(all), len(want), all)
	}
	for name, w := range want {
		if got := fmt.Sprint(all[pub(name)]); got != w {
			t.Errorf("%s inherits from %s, want %s", name, got, w)
		}
	}
}

// The record is marked as taken also when no table inherits: that mark
// is what tells such a catalog from one written before the record, and
// it is the only byte an inheritance-free catalog gains. A catalog that
// was never asked (MySQL, SQLite) carries nothing.
// A child the catalog holds no table for is a foreign table: every
// relation it inherits from, at any depth and through every parent, has a
// foreign descendant. Children the catalog knows give nothing.
func TestForeignDescendants(t *testing.T) {
	pub := func(n string) RelName { return RelName{Schema: "public", Name: n} }
	tables := func(names ...string) []Table {
		var out []Table
		for i, n := range names {
			out = append(out, Table{Schema: "public", Name: n, OID: uint32(i + 1)})
		}
		return out
	}
	c := &Catalog{Tables: tables("root", "mid", "side", "leaf", "clean", "clean_1")}
	if got := c.ForeignDescendants(); got != nil {
		t.Errorf("without a record: %v, want nil", got)
	}
	c.SetInherits(map[RelName][]RelName{
		pub("mid"):     {pub("root")},
		pub("leaf"):    {pub("mid")},
		pub("remote"):  {pub("mid"), pub("side")}, // not in Tables
		pub("clean_1"): {pub("clean")},
	})
	want := map[RelName]bool{pub("root"): true, pub("mid"): true, pub("side"): true}
	if got := c.ForeignDescendants(); !reflect.DeepEqual(got, want) {
		t.Errorf("ForeignDescendants = %v, want %v", got, want)
	}
	// The same name in another schema is another relation.
	other := &Catalog{Tables: append(tables("p"), Table{Schema: "aux", Name: "c", OID: 9})}
	other.SetInherits(map[RelName][]RelName{pub("c"): {pub("p")}})
	if got := other.ForeignDescendants(); !reflect.DeepEqual(got, map[RelName]bool{pub("p"): true}) {
		t.Errorf("a child of another schema's name counted as known: %v", got)
	}
	// Only known children: nothing.
	clean := &Catalog{Tables: tables("clean", "clean_1")}
	clean.SetInherits(map[RelName][]RelName{pub("clean_1"): {pub("clean")}})
	if got := clean.ForeignDescendants(); len(got) != 0 {
		t.Errorf("a catalog without a foreign table: %v", got)
	}
}

func TestSetInherits_MarksTheRecordAlsoWithoutInheritance(t *testing.T) {
	c := &Catalog{Tables: []Table{{Schema: "public", Name: "a", OID: 1, Cols: []Column{}}}}
	before, _ := json.Marshal(c)
	if strings.Contains(string(before), "inherit") {
		t.Fatalf("a catalog that was not asked carries the record: %s", before)
	}
	c.SetInherits(nil)
	after, _ := json.Marshal(c)
	want := `{"format":0,"schema_fp":"","inheritance":2,"tables":[{"schema":"public","name":"a","oid":1,"cols":[]}]}`
	if string(after) != want || c.Inheritance != InheritanceVersion {
		t.Errorf("catalog after SetInherits(nil):\n%s\nwant\n%s", after, want)
	}
}

// SetForeignTables sorts and compacts, and a schema without a foreign
// table leaves the bytes as they are.
func TestSetForeignTables(t *testing.T) {
	c := &Catalog{SchemaFP: "fp", Tables: []Table{{Schema: "public", Name: "t", OID: 1}}}
	before, err := EncodeCatalog(c)
	if err != nil {
		t.Fatal(err)
	}
	c.SetForeignTables(nil)
	after, err := EncodeCatalog(c)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Errorf("no foreign table must leave the bytes unchanged:\n%s\n%s", before, after)
	}
	c.SetForeignTables([]RelName{{"public", "ft"}, {"aux", "z"}, {"public", "ft"}})
	want := []RelName{{"aux", "z"}, {"public", "ft"}}
	if !reflect.DeepEqual(c.ForeignTables, want) {
		t.Errorf("ForeignTables = %v, want %v", c.ForeignTables, want)
	}
}

// Version 1 and a catalog without views state no version: both keep the
// bytes they had before the record was versioned.
func TestSetViewReadsVersion(t *testing.T) {
	view := []Table{{Schema: "main", Name: "v", OID: 1, IsView: true}}
	for _, tc := range []struct {
		name    string
		tables  []Table
		version int
		stated  bool
	}{
		{"first rules", view, 1, false},
		{"second rules", view, 2, true},
		{"no view", []Table{{Schema: "main", Name: "t", OID: 1}}, 2, false},
	} {
		c := &Catalog{SchemaFP: "fp", Tables: tc.tables}
		c.SetViewReads(nil, nil)
		c.SetViewReadsVersion(tc.version)
		b, err := EncodeCatalog(c)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(b), "view_reads_version"); got != tc.stated {
			t.Errorf("%s: version stated %v, want %v:\n%s", tc.name, got, tc.stated, b)
		}
		if c.ViewReads && (!c.HasViewReads(tc.version) || c.HasViewReads(tc.version+1)) {
			t.Errorf("%s: HasViewReads does not answer for version %d", tc.name, tc.version)
		}
		if !c.ViewReads && c.HasViewReads(1) {
			t.Errorf("%s: HasViewReads without a record", tc.name)
		}
	}
}
