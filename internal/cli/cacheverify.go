package cli

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// committedEntry is one oracle entry a run took from the committed
// cache: the rendering it answers and what the file says.
type committedEntry struct {
	cq    *compiledQuery
	ri    int
	entry *cache.OracleEntry
}

// verifyCommittedCache is `check --exhaustive`'s re-verification of the
// committed cache (design 04 §4.1, SQLETCH205). The committed tree is
// input to every other command: an edited entry or catalog changes the
// generated types and nothing that only compares keys can see it. Here
// the database is the judge: committed is compared with the live
// snapshot, and every committed entry the run uses with a fresh
// Describe of its rendering, as the bytes the store would write.
//
// Where a database reset reassigns object identities (drv.epochNeutral,
// PostgreSQL) both sides are first rewritten the same way, so another
// epoch is not a difference.
//
// It writes nothing, and the run adopts the server record (env.json)
// only after it reported no difference. Entries are not compared against a catalog that
// already differs: their provenance means nothing without it.
func verifyCommittedCache(ctx context.Context, drv driver, cfg config.Config, o dialect.Oracle,
	committed, live *cache.Catalog, hits []committedEntry,
) ([]diagnostics.Diagnostic, error) {
	same := func(e *cache.OracleEntry) *cache.OracleEntry { return e }
	committedEntryForm, liveEntryForm := same, same
	if drv.epochNeutral != nil {
		committed, committedEntryForm = drv.epochNeutral(committed)
		live, liveEntryForm = drv.epochNeutral(live)
	}
	if !sameCatalog(committed, live) {
		return []diagnostics.Diagnostic{cacheMismatchDiag(cfg, diagnostics.Span{File: cfg.Path},
			cache.CatalogFile, catalogDifference(committed, live))}, nil
	}

	var diags []diagnostics.Diagnostic
	rejected := map[*compiledQuery]bool{}
	for _, h := range hits {
		r := h.cq.rs[h.ri]
		if r.Kind == ast.RenderInteraction && rejected[h.cq] {
			continue // most likely the same cause once more
		}
		desc, err := o.Describe(ctx, r.SQL)
		if err != nil {
			rejected[h.cq] = true
			diags = append(diags, oracleDiag(h.cq.q, r, err))
			continue
		}
		want := liveEntryForm(dialect.EntryFromDesc(h.entry.SchemaFP, r.SQL, desc))
		got := committedEntryForm(h.entry)
		wantBytes, err := cache.EncodeOracle(want)
		if err != nil {
			return nil, err
		}
		gotBytes, err := cache.EncodeOracle(got)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			rejected[h.cq] = true
			difference, relation := entryDifference(got, want)
			var also []string
			if relation && drv.epochNeutral != nil {
				// The comparison reads an entry's source relation
				// through the catalog's relation ids, which the
				// epoch-neutral form hides in the catalog itself: an
				// id edited there shows only here.
				catalog := cacheFilePath(cfg, cache.CatalogFile)
				difference += fmt.Sprintf(" (the entry names the relation by the id %s gives it, so the edit is in either file)", catalog)
				also = append(also, catalog)
			}
			diags = append(diags, cacheMismatchDiag(cfg, h.cq.q.HeaderSpan,
				cache.OracleFileName(oracleRef(h.cq.slug, h.cq.q.Name, r)), difference, also...))
		}
	}
	return diags, nil
}

// cacheFilePath is a committed cache file as diagnostics name it (rel:
// its slash path inside the cache directory).
func cacheFilePath(cfg config.Config, rel string) string {
	return path.Join(filepath.ToSlash(cfg.Cache.Path), rel)
}

// cacheMismatchDiag is SQLETCH205 for one committed cache file (rel:
// its slash path inside the cache directory). The fix it names works on
// a warm cache: generate reads a missing file from the database, while
// a file that is present and keyed right is a hit it never rewrites.
// also are the files (cacheFilePath) the difference can come from as
// well; the hint has them deleted too.
func cacheMismatchDiag(cfg config.Config, span diagnostics.Span, rel, difference string, also ...string) diagnostics.Diagnostic {
	file := cacheFilePath(cfg, rel)
	d := diagnostics.Errorf(diagnostics.CodeCacheMismatch, span,
		"the committed cache does not match what the database reports: %s: %s; generated types follow the cache, so a file that differs from the database yields code the database does not back",
		file, difference)
	files, rewrites := file, "it rewrites the file"
	if len(also) > 0 {
		files, rewrites = strings.Join(append([]string{file}, also...), " and "), "it rewrites the files"
	}
	d.Hint = fmt.Sprintf("delete %s and run `sqletch generate`: %s from the database; review the diff before committing it", files, rewrites)
	return d
}

// catalogDifference names the first place two catalogs differ, in
// snapshot order. Both are in the form verifyCommittedCache compared.
func catalogDifference(committed, live *cache.Catalog) string {
	// First: under other rules the same schema gives other facts, and
	// a difference below would name a symptom.
	if d, differs := recordDifference(committed, live); differs {
		return d
	}
	for i := range committed.Tables {
		ct := &committed.Tables[i]
		if i >= len(live.Tables) {
			return fmt.Sprintf("the cache lists relation %s.%s, the database does not", ct.Schema, ct.Name)
		}
		lt := &live.Tables[i]
		if ct.Schema != lt.Schema || ct.Name != lt.Name {
			return fmt.Sprintf("relation %d is %s.%s in the cache and %s.%s in the database", i+1, ct.Schema, ct.Name, lt.Schema, lt.Name)
		}
		for j := range ct.Cols {
			cc := &ct.Cols[j]
			if j >= len(lt.Cols) {
				return fmt.Sprintf("the cache lists column %s.%s, the database does not", ct.Name, cc.Name)
			}
			if lc := &lt.Cols[j]; *cc != *lc {
				return fmt.Sprintf("column %s.%s differs (cache: %s; database: %s)", ct.Name, cc.Name, describeColumn(cc), describeColumn(lc))
			}
		}
		if len(lt.Cols) > len(ct.Cols) {
			return fmt.Sprintf("the database has column %s.%s, the cache does not", lt.Name, lt.Cols[len(ct.Cols)].Name)
		}
		one, another := *ct, *lt
		one.Cols, another.Cols = nil, nil
		a, errA := cache.EncodeCatalog(&cache.Catalog{SchemaFP: committed.SchemaFP, Tables: []cache.Table{one}})
		b, errB := cache.EncodeCatalog(&cache.Catalog{SchemaFP: committed.SchemaFP, Tables: []cache.Table{another}})
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			return fmt.Sprintf("the record of relation %s.%s differs", ct.Schema, ct.Name)
		}
	}
	if len(live.Tables) > len(committed.Tables) {
		lt := &live.Tables[len(committed.Tables)]
		return fmt.Sprintf("the database has relation %s.%s, the cache does not", lt.Schema, lt.Name)
	}
	return "the catalog-level records differ"
}

// recordDifference names a difference of a record's version
// (cache.Catalog.Nullability, Inheritance, ViewReadsRecord): the committed
// catalog was written under other snapshot rules, whatever else differs. A
// catalog without views has no record of their reads, so that one counts only
// between two catalogs that hold views: otherwise the schema differs.
func recordDifference(committed, live *cache.Catalog) (string, bool) {
	committedViews, liveViews := committed.ViewReadsRecord(), live.ViewReadsRecord()
	if isView := func(t cache.Table) bool { return t.IsView }; !slices.ContainsFunc(committed.Tables, isView) || !slices.ContainsFunc(live.Tables, isView) {
		committedViews, liveViews = 0, 0
	}
	for _, r := range []struct {
		name            string
		committed, live int
	}{
		{"nullability", committed.Nullability, live.Nullability},
		{"relations (`inheritance`)", committed.Inheritance, live.Inheritance},
		{"view reads", committedViews, liveViews},
	} {
		if r.committed != r.live {
			return fmt.Sprintf("the cache was written under %s record version %d, this sqletch reads the schema under version %d (the snapshot rules changed, the schema need not have)",
				r.name, r.committed, r.live), true
		}
	}
	return "", false
}

func describeColumn(c *cache.Column) string {
	null := "nullable"
	if c.NotNull {
		null = "not null"
	}
	def := "no default"
	if c.HasDefault {
		def = "has a default"
	}
	if c.AutoIncrement {
		def = "auto_increment"
	}
	coll := ""
	if c.Collation != "" {
		coll = " COLLATE " + c.Collation
	}
	return fmt.Sprintf("%q, attribute %d, type %s%s (%d), %s, %s", c.Name, c.Att, c.TypeName, coll, c.TypeOID, null, def)
}

// entryDifference names the first place two oracle entries differ. Both
// are in the form verifyCommittedCache compared. relation reports that
// the place is a result column's source relation.
func entryDifference(committed, live *cache.OracleEntry) (difference string, relation bool) {
	if len(committed.Params) != len(live.Params) {
		return fmt.Sprintf("the cache records %d parameters, the database reports %d", len(committed.Params), len(live.Params)), false
	}
	for i := range committed.Params {
		cp, lp := &committed.Params[i], &live.Params[i]
		if cp.OID != lp.OID || cp.Name != lp.Name {
			return fmt.Sprintf("parameter %d is %s (%d) in the cache and %s (%d) in the database", i+1, cp.Name, cp.OID, lp.Name, lp.OID), false
		}
		if cp.Schema != lp.Schema || cp.Kind != lp.Kind || !sameStrings(cp.Labels, lp.Labels) {
			return fmt.Sprintf("the description of parameter %d's type %s differs", i+1, cp.Name), false
		}
	}
	if len(committed.Columns) != len(live.Columns) {
		return fmt.Sprintf("the cache records %d result columns, the database reports %d", len(committed.Columns), len(live.Columns)), false
	}
	for i := range committed.Columns {
		cc, lc := &committed.Columns[i], &live.Columns[i]
		switch {
		case cc.Name != lc.Name:
			return fmt.Sprintf("result column %d is %q in the cache and %q in the database", i+1, cc.Name, lc.Name), false
		case cc.OID != lc.OID || cc.TypeName != lc.TypeName:
			return fmt.Sprintf("result column %d (%s) is %s (%d) in the cache and %s (%d) in the database", i+1, cc.Name, cc.TypeName, cc.OID, lc.TypeName, lc.OID), false
		case cc.TypeSchema != lc.TypeSchema || cc.TypeKind != lc.TypeKind || !sameStrings(cc.TypeLabels, lc.TypeLabels):
			return fmt.Sprintf("the description of result column %d (%s)'s type %s differs", i+1, cc.Name, cc.TypeName), false
		case cc.SrcRel != lc.SrcRel:
			return fmt.Sprintf("the source relation of result column %d (%s) differs", i+1, cc.Name), true
		case cc.SrcAtt != lc.SrcAtt:
			return fmt.Sprintf("the source column of result column %d (%s) differs (cache: attribute %d; database: attribute %d)", i+1, cc.Name, cc.SrcAtt, lc.SrcAtt), false
		}
	}
	return "the entries differ", false
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
