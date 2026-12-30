package postgres

import (
	"bytes"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
)

func epochFixture(base uint32) (*cache.Catalog, *cache.OracleEntry) {
	cat := &cache.Catalog{SchemaFP: "fp", Tables: []cache.Table{
		{Schema: "public", Name: "t", OID: base + 10, Cols: []cache.Column{
			{Name: "id", Att: 1, TypeOID: 20, TypeName: "int8", NotNull: true},
			{Name: "mood", Att: 2, TypeOID: base + 1, TypeName: "mood"},
		}},
		{Schema: "public", Name: "u", OID: base + 20, Cols: []cache.Column{
			{Name: "id", Att: 1, TypeOID: 20, TypeName: "int8", NotNull: true},
		}},
	}}
	e := &cache.OracleEntry{
		SchemaFP: "fp", RenderedSQL: "SELECT",
		Params: []cache.EntryType{{OID: base + 1, Name: "mood", Schema: "public", Kind: "e", Labels: []string{"a"}}},
		Columns: []cache.EntryColumn{
			{Name: "id", OID: 20, TypeName: "int8", SrcRel: base + 20, SrcAtt: 1},
			{Name: "mood", OID: base + 1, TypeName: "mood", TypeSchema: "public", TypeKind: "e", TypeLabels: []string{"a"}, SrcRel: base + 10, SrcAtt: 2},
			{Name: "relname", OID: 19, TypeName: "name", SrcRel: 1259, SrcAtt: 2}, // pg_class: a fixed OID
			{Name: "f", OID: 25, TypeName: "text", SrcRel: base + 99, SrcAtt: 1},  // not in the snapshot
			{Name: "n", OID: 23, TypeName: "int4"},
		},
	}
	return cat, e
}

func epochBytes(t *testing.T, cat *cache.Catalog, e *cache.OracleEntry) (catalog, entry []byte) {
	t.Helper()
	nc, form := EpochNeutral(cat)
	catalog, err := cache.EncodeCatalog(nc)
	if err != nil {
		t.Fatal(err)
	}
	entry, err = cache.EncodeOracle(form(e))
	if err != nil {
		t.Fatal(err)
	}
	return catalog, entry
}

// Two epochs of one schema compare equal; the inputs are not modified.
func TestEpochNeutral_EpochsCompareEqual(t *testing.T) {
	cat1, e1 := epochFixture(16384)
	cat2, e2 := epochFixture(40000)
	c1, o1 := epochBytes(t, cat1, e1)
	c2, o2 := epochBytes(t, cat2, e2)
	if !bytes.Equal(c1, c2) {
		t.Errorf("catalogs differ across epochs:\n%s\n%s", c1, c2)
	}
	if !bytes.Equal(o1, o2) {
		t.Errorf("entries differ across epochs:\n%s\n%s", o1, o2)
	}
	wantCat, wantEntry := epochFixture(16384)
	if cat1.Tables[0].OID != wantCat.Tables[0].OID || cat1.Tables[0].Cols[1].TypeOID != wantCat.Tables[0].Cols[1].TypeOID ||
		e1.Columns[0].SrcRel != wantEntry.Columns[0].SrcRel || e1.Params[0].OID != wantEntry.Params[0].OID {
		t.Error("EpochNeutral modified its input")
	}
}

// Everything that is not an epoch identity still differs.
func TestEpochNeutral_KeepsRealDifferences(t *testing.T) {
	cat0, e0 := epochFixture(16384)
	baseCat, baseEntry := epochBytes(t, cat0, e0)
	for name, mutate := range map[string]func(*cache.Catalog, *cache.OracleEntry){
		"column nullability":          func(c *cache.Catalog, _ *cache.OracleEntry) { c.Tables[0].Cols[1].NotNull = true },
		"built-in column type":        func(c *cache.Catalog, _ *cache.OracleEntry) { c.Tables[0].Cols[0].TypeOID = 23 },
		"user type name":              func(c *cache.Catalog, _ *cache.OracleEntry) { c.Tables[0].Cols[1].TypeName = "other" },
		"provenance to another table": func(_ *cache.Catalog, e *cache.OracleEntry) { e.Columns[0].SrcRel = e.Columns[1].SrcRel },
		"provenance attribute":        func(_ *cache.Catalog, e *cache.OracleEntry) { e.Columns[1].SrcAtt = 1 },
		"provenance removed":          func(_ *cache.Catalog, e *cache.OracleEntry) { e.Columns[0].SrcRel = 0 },
		"provenance to a system rel":  func(_ *cache.Catalog, e *cache.OracleEntry) { e.Columns[0].SrcRel = 1259 },
		"provenance to an unknown":    func(_ *cache.Catalog, e *cache.OracleEntry) { e.Columns[0].SrcRel = 99999 },
		"system rel changed":          func(_ *cache.Catalog, e *cache.OracleEntry) { e.Columns[2].SrcRel = 1249 },
		"enum labels":                 func(_ *cache.Catalog, e *cache.OracleEntry) { e.Params[0].Labels = []string{"b"} },
		"built-in type made user":     func(_ *cache.Catalog, e *cache.OracleEntry) { e.Columns[4].OID = 16400 },
		"result type":                 func(_ *cache.Catalog, e *cache.OracleEntry) { e.Columns[4].OID = 20 },
	} {
		cat, e := epochFixture(16384)
		mutate(cat, e)
		c, o := epochBytes(t, cat, e)
		if bytes.Equal(c, baseCat) && bytes.Equal(o, baseEntry) {
			t.Errorf("%s: the difference was normalized away", name)
		}
	}
}
