package encryption

import (
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

const rawHint = "a statement that has to exchange the stored bytes, such as a key rotation, is listed in encryption.raw_queries"

// Check judges one query in every verification rendering and returns what
// generated code has to encrypt and decrypt, nil when that is nothing. q,
// rs and descs are the woven query, its renderings and their descriptions;
// paramTypes are the final parameter types.
func (s *Set) Check(q *template.QueryTemplate, rs []ast.Rendering, descs []dialect.Desc,
	paramTypes map[string]dialect.TypeRef) (*Plan, []diagnostics.Diagnostic, error) {

	if s == nil || s.raw[q.Name] {
		return nil, nil, nil
	}
	plan := &Plan{Params: map[string]Use{}, Results: map[int]Use{}}
	var diags []diagnostics.Diagnostic
	for i, r := range rs {
		tree, err := s.frontend.Parse(r.SQL)
		if err != nil {
			return nil, nil, fmt.Errorf("internal: rendering re-parse: %w", err)
		}
		c := &checker{Set: s, q: q, r: r, tree: tree, paramTypes: paramTypes,
			plan: &Plan{Params: map[string]Use{}, Results: map[int]Use{}}}
		c.check(descs[i])
		for _, d := range c.diags {
			if !slices.Contains(diags, d) {
				diags = append(diags, d)
			}
		}
		if len(c.diags) > 0 {
			continue
		}
		// A parameter has one occurrence, so the renderings that hold it
		// cannot differ; a result column is in all of them.
		maps.Copy(plan.Params, c.plan.Params)
		if i == 0 {
			plan.Results = c.plan.Results
		} else if len(diags) == 0 && !reflect.DeepEqual(plan.Results, c.plan.Results) {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeEncryptedUse, q.HeaderSpan,
				"%s returns different encrypted columns, or identifies their record differently, in different shapes; generated code decrypts a result column in one way only", q.Name))
		}
	}
	if len(diags) > 0 || len(plan.Params)+len(plan.Results) == 0 {
		return nil, diags, nil
	}
	return plan, nil, nil
}

// checker judges one rendering.
type checker struct {
	*Set
	q          *template.QueryTemplate
	r          ast.Rendering
	tree       dialect.Tree
	paramTypes map[string]dialect.TypeRef
	plan       *Plan
	diags      []diagnostics.Diagnostic

	rels []dialect.RelRef
	flow dialect.ColumnFlow
	// named counts the places that name each encrypted table, at any depth.
	named map[*cache.Table]int
	// placed are the locations of references that the check has accounted for.
	placed map[int]bool
}

func (c *checker) refuse(code diagnostics.Code, loc int, hint, format string, args ...any) {
	span := c.q.HeaderSpan
	if loc >= 0 {
		t, _ := c.r.Map.ToTemplate(loc)
		span = diagnostics.Span{File: span.File, Start: t, End: t + 1}
	}
	d := diagnostics.Errorf(code, span, format, args...)
	d.Hint = hint
	c.diags = append(c.diags, d)
}

func (c *checker) use(loc int, hint, format string, args ...any) {
	c.refuse(diagnostics.CodeEncryptedUse, loc, hint, format, args...)
}

func (c *checker) check(desc dialect.Desc) {
	c.rels = c.tree.Relations()
	c.named, c.placed = map[*cache.Table]int{}, map[int]bool{}
	c.checkTargets()
	for _, t := range c.tree.DeepTables() {
		for _, e := range c.encryptedNamed(t.Schema, t.Name) {
			c.named[e]++
			if len(c.tablesNamed(t.Schema, t.Name)) > 1 {
				c.use(t.Loc, "write the schema in front of the name",
					"%s can be the encrypted table %s.%s or another relation of that name", t.Name, e.Schema, e.Name)
			}
		}
	}
	if len(c.named) == 0 {
		c.checkSources(desc, nil)
		return
	}
	flows, ok := c.tree.(dialect.ColumnFlows)
	if !ok || c.tree.Kind() == dialect.StmtOther {
		c.use(-1, rawHint, "the statement names an encrypted table in a form that sqletch does not analyze")
		return
	}
	c.flow = flows.ColumnFlow()
	c.checkNames()
	c.checkWrites()
	out := c.outputs()
	c.checkRefs()
	if len(c.diags) > 0 {
		return
	}
	c.checkSources(desc, out)
	if len(c.diags) == 0 {
		c.openResults(desc)
	}
}

// encryptedNamed returns the encrypted tables that a written name may denote.
func (c *checker) encryptedNamed(schema, name string) []*cache.Table {
	var out []*cache.Table
	for _, t := range c.tablesNamed(schema, name) {
		if c.related[relName(t)] == t {
			out = append(out, t)
		}
	}
	return out
}

// encrypted returns the encrypted column of t that name spells, nil without.
func (c *checker) encrypted(t *cache.Table, name string) *Column {
	for _, e := range c.columns {
		if e.table == t && c.colFold(e.col.Name) == c.colFold(name) {
			return e
		}
	}
	return nil
}

// orDeclare is the second half of a hint about a relation that shares rows
// with an encrypted table: only a table of the snapshot can be declared.
func (s *Set) orDeclare(n cache.RelName) string {
	for i := range s.cat.Tables {
		if t := &s.cat.Tables[i]; relName(t) == n && !t.IsView {
			return ", or declare the column of " + t.Name + " in encryption.columns too"
		}
	}
	return ""
}

// checkTargets refuses a write that stores rows of an encrypted table
// through another relation, whose columns are not declared, and one in a
// data-modifying CTE.
func (c *checker) checkTargets() {
	target := func(loc int, schema, name string, nested bool) {
		names := []cache.RelName{{Schema: schema, Name: name}}
		for _, t := range c.tablesNamed(schema, name) {
			names = append(names, relName(t))
		}
		for _, in := range c.cat.Inherits { // may name a foreign table
			if c.relFold(in.Child.Name) == c.relFold(name) && (schema == "" || c.relFold(in.Child.Schema) == c.relFold(schema)) {
				names = append(names, in.Child)
			}
		}
		for _, n := range names {
			t := c.related[n]
			switch {
			case t == nil:
			case relName(t) != n:
				c.use(loc, "write to "+t.Name+c.orDeclare(n),
					"%s stores rows that are read as rows of %s, which has encrypted columns; its own columns are not declared, so they would take plaintext", name, t.Name)
				return
			case nested:
				c.use(loc, "write to the table in the statement itself, or in a statement of its own",
					"a data-modifying WITH query writes %s, which has encrypted columns; sqletch encrypts the values of the statement itself only", name)
				return
			}
		}
	}
	if k := c.tree.Kind(); k == dialect.StmtInsert || k == dialect.StmtUpdate {
		for i, r := range c.rels {
			if r.Table != "" && (i == 0 && k == dialect.StmtInsert || k == dialect.StmtUpdate && c.mayWrite(i)) {
				target(r.Loc, r.Schema, r.Table, false)
			}
		}
	}
	for _, d := range c.tree.NestedDML() {
		if d.Kind != dialect.StmtDelete {
			target(d.Loc, d.Schema, d.Table, true)
		}
	}
}

// mayWrite reports whether an UPDATE may write relation i. The facade marks
// the one target; it marks none when the text does not tell which one is.
func (c *checker) mayWrite(i int) bool {
	marked := slices.ContainsFunc(c.rels, func(r dialect.RelRef) bool { return r.DMLTarget })
	return c.rels[i].DMLTarget || !marked
}

// checkNames refuses the forms in which a name does not settle what it
// reads.
func (c *checker) checkNames() {
	for _, cte := range c.tree.CTEs() {
		if len(c.encryptedNamed("", cte.Name)) > 0 {
			c.use(-1, "rename the WITH query", "the WITH query %s has the name of a table with encrypted columns", cte.Name)
		}
	}
	for _, r := range c.rels {
		if len(c.encryptedNamed(r.Schema, r.Table)) == 0 || r.Table == "" {
			continue
		}
		if r.Renamed || r.JoinAliased || r.JoinAliasHidden || r.JoinColumnsRenamed || len(r.ColumnAliases) > 0 {
			c.use(r.Loc, "give the table itself an alias, without a column list",
				"an alias around %s, or a column list after it, renames its columns, and sqletch does not follow an encrypted column through a renaming", r.Table)
		}
	}
	using, natural := c.tree.MergedColumns()
	for _, e := range c.columns {
		if c.relCount(e.table) == 0 {
			continue
		}
		if natural || slices.ContainsFunc(using, func(u string) bool { return c.colFold(u) == c.colFold(e.col.Name) }) {
			c.use(-1, "join with ON", "a NATURAL join or USING may compare the encrypted column %s: equal plaintexts have different stored values", e.Label)
			return
		}
	}
}

// relCount counts the statement's own FROM items and targets that are t.
func (c *checker) relCount(t *cache.Table) int {
	n := 0
	for _, r := range c.rels {
		if r.Table != "" && slices.Contains(c.encryptedNamed(r.Schema, r.Table), t) {
			n++
		}
	}
	return n
}

// reading is what a column reference can read.
type reading struct {
	columns []*Column // the encrypted columns among its readings
	// rel is the index in rels of the relation that it certainly reads, -1
	// when it has another reading or stands in a subquery.
	rel int
}

// source is one FROM item that can supply a name.
type source struct {
	name, schema, table string
	rel                 int // -1 in a subquery
}

// read resolves a column path written at ref.
func (c *checker) read(ref dialect.ColRef) reading {
	out := reading{rel: -1}
	if len(ref.Fields) == 0 {
		return out
	}
	name := ref.Fields[len(ref.Fields)-1]
	if c.tree.HasSetOperation() {
		// Relations does not tell the operands' relations apart.
		out.columns = c.anyEncrypted(name)
		return out
	}
	var srcs []source
	for _, it := range ref.Scope {
		srcs = append(srcs, source{it.Name, it.Schema, it.Table, -1})
	}
	scoped := len(srcs)
	if !ref.Detached {
		for i, r := range c.rels {
			n := r.Alias
			if n == "" {
				n = r.Table
			}
			srcs = append(srcs, source{n, r.Schema, r.Table, i})
		}
	}
	if len(ref.Fields) > 1 {
		qual := ref.Fields[len(ref.Fields)-2]
		named := func(x source) bool { return c.relFold(x.name) == c.relFold(qual) }
		inner := slices.ContainsFunc(srcs[:scoped], named)
		kept := slices.DeleteFunc(slices.Clone(srcs), func(x source) bool { return !named(x) || inner && x.rel >= 0 })
		if len(kept) == 0 {
			// `excluded.c`, `old.c`, a row alias: not a FROM item, and it
			// can be a row of the encrypted table.
			kept = []source{{rel: -1}}
		}
		srcs = kept
	}
	readings := 0
	for _, x := range srcs {
		if x.table == "" { // can have any column
			readings++
			out.columns = append(out.columns, c.anyEncrypted(name)...)
			continue
		}
		tables := c.tablesNamed(x.schema, x.table)
		for _, t := range tables {
			if c.colNamed(t, name) == nil {
				continue
			}
			readings++
			out.rel = x.rel
			if e := c.encrypted(t, name); e != nil {
				out.columns = append(out.columns, e)
			}
		}
		if len(tables) == 0 { // a relation that the snapshot does not hold
			readings++
		}
	}
	if readings == 0 { // the relation that has it is not listed
		out.columns = c.anyEncrypted(name)
	}
	if readings != 1 {
		out.rel = -1
	}
	return out
}

// anyEncrypted returns the encrypted columns called name of the tables that
// the statement names.
func (c *checker) anyEncrypted(name string) []*Column {
	var out []*Column
	for _, e := range c.columns {
		if c.named[e.table] > 0 && c.colFold(e.col.Name) == c.colFold(name) {
			out = append(out, e)
		}
	}
	return out
}

// top reads a path that stands in the statement itself.
func (c *checker) top(fields []string) reading { return c.read(dialect.ColRef{Fields: fields}) }

// checkWrites judges the assignments and plans the encryption of the
// parameters they store.
func (c *checker) checkWrites() {
	kind := c.tree.Kind()
	if kind != dialect.StmtInsert && kind != dialect.StmtUpdate {
		return
	}
	targets := map[*cache.Table]int{} // encrypted tables the statement may write, with their relation
	certain := 0
	for i, r := range c.rels {
		if kind == dialect.StmtInsert && i > 0 || kind == dialect.StmtUpdate && !c.mayWrite(i) {
			continue
		}
		certain++
		for _, t := range c.encryptedNamed(r.Schema, r.Table) {
			targets[t] = i
		}
	}
	for t, rel := range targets { //maporder:ok an INSERT or UPDATE of one target has one entry, and one without a certain target is refused with the first finding
		if c.flow.Unlisted {
			c.use(c.rels[rel].Loc, "list the columns after the table name",
				"an INSERT without a column list stores values by position, and %s has encrypted columns", t.Name)
			return
		}
		for _, w := range c.flow.Writes {
			c.checkWrite(t, rel, w, certain == 1)
		}
	}
}

func (c *checker) checkWrite(t *cache.Table, rel int, w dialect.ColumnWrite, certain bool) {
	e := c.encrypted(t, w.Column)
	if e == nil {
		changes := c.tree.Kind() == dialect.StmtUpdate || w.Arm
		if o, rc := c.boundTo(t, w.Column); o != nil && changes {
			name := w.Column
			if c.colFold(name) != c.colFold(rc.col.Name) {
				name += ", another name of " + rc.col.Name
			}
			c.refuse(diagnostics.CodeEncryptedRecord, w.Loc,
				"delete the row and insert it again with the new "+rc.col.Name+"; "+rawHint,
				"the statement changes %s, which identifies the record that %s is encrypted for: the stored value could not be decrypted afterwards", name, o.Label)
		}
		return
	}
	switch {
	case !certain:
		c.use(w.Loc, "update the table in a statement of its own", "an UPDATE of several tables sets %s, and the statement does not say which table's column it is", e.Label)
	case w.Arm:
		c.use(w.Loc, "update the row in a statement of its own; "+rawHint,
			"the conflict arm sets the encrypted column %s: the row it updates is found by the conflict, so the statement does not identify the record to encrypt for", e.Label)
	case w.Kind == dialect.WriteNull:
	case w.Kind != dialect.WriteParam:
		c.use(w.Loc, "pass the value as a parameter of its own, without a cast; "+rawHint,
			"%s is encrypted, and this value is no single parameter: the database would store it without encryption", e.Label)
	default:
		c.seal(e, rel, w)
	}
}

// boundTo returns an encrypted column of t and the column of its record that
// a write to name changes.
func (c *checker) boundTo(t *cache.Table, name string) (*Column, RecordColumn) {
	for _, e := range c.columns {
		if e.table != t {
			continue
		}
		for _, r := range e.Record {
			if c.writes(t, name, r) {
				return e, r
			}
		}
	}
	return nil, RecordColumn{}
}

// writes reports whether a write to name can store a value in the record
// column rc of t: under its own name, or as the row's key (SQLite `rowid`,
// MySQL `_rowid`). The catalog does not say which column is the key, so
// every record column that can be it counts.
func (c *checker) writes(t *cache.Table, name string, rc RecordColumn) bool {
	if c.colNamed(t, name) != nil {
		return c.colFold(name) == c.colFold(rc.col.Name)
	}
	res := dialect.ResolutionOf(c.profile)
	return slices.Contains(res.RowKey, c.colFold(name)) &&
		rc.Kind == dialect.StorageInt && rc.col.NotNull && (rc.col.HasDefault || !res.RowKeyDefaulted)
}

func (c *checker) seal(e *Column, rel int, w dialect.ColumnWrite) {
	name, ok := c.r.ParamAt(w.Loc)
	p := c.q.Params[name]
	if !ok || p == nil || !c.valueParam(p) || len(p.Occurrences) != 1 {
		c.use(w.Loc, "give the value a parameter of its own",
			"parameter %q is stored in the encrypted column %s and has another use in the query, where the database would see the encrypted value", name, e.Label)
		return
	}
	if k := dialect.StorageKindOf(c.types, c.paramTypes[name].OID); k != dialect.StorageBinary && k != dialect.StorageFixedBinary {
		c.use(w.Loc, "annotate it with the column's type, e.g. `-- @param "+name+": blob`; the generated Go type is still that of the plaintext",
			"parameter %q is stored in the encrypted column %s, but its type is %s: the database receives the encrypted bytes", name, e.Label, c.paramTypes[name].Name)
		return
	}
	u := Use{Column: e}
	for _, rc := range e.Record {
		if c.tree.Kind() == dialect.StmtInsert {
			n := 0
			for _, o := range c.flow.Writes {
				if !o.Arm && o.Row == w.Row && c.writes(e.table, o.Column, rc) {
					n++
				}
			}
			if n > 1 {
				c.refuse(diagnostics.CodeEncryptedRecord, w.Loc, "list "+rc.Name+" once, and no other name of it",
					"%s is encrypted for the record (%s), and the statement stores %s more than once in a row, also under another name of the column", e.Label, recordNames(e), rc.Name)
				return
			}
		}
		var src Source
		var ok bool
		hint := "add `AND " + rc.Name + " = :" + rc.Name + "` to the WHERE clause, outside of any optional block"
		if c.tree.Kind() == dialect.StmtInsert {
			src, ok = c.insertedRecord(rc, w.Row)
			hint = "insert " + rc.Name + " as a required parameter of its own; for a generated " + rc.Name + ", insert the row without the value and set it with an UPDATE"
		} else {
			src, ok = c.comparedRecord(rc, rel)
		}
		if !ok {
			c.refuse(diagnostics.CodeEncryptedRecord, w.Loc, hint,
				"%s is encrypted for the record (%s), and the statement does not give %s as a parameter in every shape", e.Label, recordNames(e), rc.Name)
			return
		}
		u.Record = append(u.Record, src)
	}
	c.plan.Params[name] = u
}

func recordNames(e *Column) string {
	out := ""
	for i, r := range e.Record {
		if i > 0 {
			out += ", "
		}
		out += r.Name
	}
	return out
}

// insertedRecord finds the parameter that the VALUES row stores in rc.
func (c *checker) insertedRecord(rc RecordColumn, row int) (Source, bool) {
	for _, w := range c.flow.Writes {
		if !w.Arm && w.Row == row && w.Kind == dialect.WriteParam && c.colFold(w.Column) == c.colFold(rc.col.Name) {
			name, ok := c.recordParam(rc, w.Loc)
			return Source{RecordColumn: rc, Param: name, NonZero: rc.Generated}, ok
		}
	}
	return Source{}, false
}

// comparedRecord finds the parameter that the WHERE clause compares with
// column rc of relation rel.
func (c *checker) comparedRecord(rc RecordColumn, rel int) (Source, bool) {
	for _, eq := range c.flow.Equalities {
		if c.top(eq.Fields).rel != rel || c.colFold(eq.Fields[len(eq.Fields)-1]) != c.colFold(rc.col.Name) {
			continue
		}
		if name, ok := c.recordParam(rc, eq.Loc); ok {
			return Source{RecordColumn: rc, Param: name}, true
		}
	}
	return Source{}, false
}

// recordParam returns the parameter at loc when it has a value in every
// shape and a type whose Go value is encoded as the column's is.
func (c *checker) recordParam(rc RecordColumn, loc int) (string, bool) {
	name, ok := c.r.ParamAt(loc)
	p := c.q.Params[name]
	if !ok || p == nil || p.Optional || !c.valueParam(p) || !c.r.InSkeleton(loc) {
		return "", false
	}
	return name, sameEncoding(rc.Kind, dialect.StorageKindOf(c.types, c.paramTypes[name].OID))
}

func sameEncoding(column, value dialect.StorageKind) bool {
	if column == dialect.StorageFixedBinary || column == dialect.StorageBinary {
		return value == dialect.StorageFixedBinary || value == dialect.StorageBinary
	}
	return column == value
}

// valueParam reports a parameter that is a plain value: no list, no @when
// literal, no predicate argument.
func (c *checker) valueParam(p *template.Param) bool {
	for _, o := range p.Occurrences {
		if o.InIn || o.InFilterTree {
			return false
		}
	}
	return !slices.ContainsFunc(c.q.GuardAtoms, func(g template.GuardAtom) bool { return g.Param == p.Name && g.IsValue() })
}

// outputs accounts for the select or RETURNING items that return an
// encrypted column and counts, per column, how often that is.
func (c *checker) outputs() map[*Column]int {
	out := map[*Column]int{}
	items := c.flow.Items
	if c.tree.HasSetOperation() {
		items = nil // the result is no row of one table
	}
	var aliases []string
	stars := false
	for i, it := range items {
		if it.Star {
			stars = true
			for k, r := range c.rels {
				if it.Loc < 0 || !c.starCovers(it, r, k) {
					continue
				}
				for _, t := range c.encryptedNamed(r.Schema, r.Table) {
					c.placed[it.Loc] = true
					for _, e := range c.columns {
						if e.table == t {
							out[e]++
						}
					}
				}
			}
			continue
		}
		if it.Column == nil {
			continue
		}
		rd := c.top(it.Column)
		if len(rd.columns) != 1 || rd.rel < 0 {
			continue // refused as any other reference
		}
		c.placed[it.Loc] = true
		out[rd.columns[0]]++
		if it.Name != "" {
			aliases = append(aliases, it.Name)
		}
		if slices.Contains(c.flow.Ordinals, i+1) || stars && len(c.flow.Ordinals) > 0 {
			c.use(it.Loc, "", "ORDER BY or GROUP BY reads %s by its position: the stored values have no order and are never equal", rd.columns[0].Label)
		}
	}
	if len(out) == 0 {
		return out
	}
	if c.flow.Distinct {
		c.use(-1, "", "SELECT DISTINCT compares an encrypted column: equal plaintexts have different stored values, so no row is removed")
	}
	if stars && len(c.flow.Ordinals) > 0 && len(aliases) == 0 {
		c.use(-1, "name the column", "ORDER BY or GROUP BY reads a result column by its position behind a star that returns an encrypted column")
	}
	for _, ref := range c.tree.ColumnRefs() {
		if len(ref.Fields) == 1 && !ref.Star && !c.placed[ref.Loc] && !ref.InSubquery &&
			slices.ContainsFunc(aliases, func(a string) bool { return c.colFold(a) == c.colFold(ref.Fields[0]) }) {
			c.use(ref.Loc, "give the encrypted column another alias", "%s can read the encrypted result column of that name", ref.Fields[0])
		}
	}
	for _, e := range c.columns {
		if out[e] > 0 && c.named[e.table] > 1 {
			c.use(-1, "read the encrypted columns in a statement of their own",
				"the statement names %s more than once and returns its encrypted column %s: the record of the returned value cannot be told apart from the other rows", e.table.Name, e.Label)
		}
	}
	return out
}

func (c *checker) starCovers(it dialect.FlowItem, r dialect.RelRef, index int) bool {
	if len(it.Qualifier) == 0 {
		return true
	}
	name := r.Alias
	if name == "" {
		name = r.Table
	}
	return c.relFold(it.Qualifier[len(it.Qualifier)-1]) == c.relFold(name)
}

// checkRefs refuses every reference to an encrypted column that is not
// placed: no result column and no null test.
func (c *checker) checkRefs() {
	nested := false
	for t, n := range c.named {
		nested = nested || n > c.relCount(t)
	}
	if c.flow.NestedStar && nested {
		c.use(-1, "list the columns in the subquery; EXISTS needs no column, write SELECT 1",
			"a star in a subquery may return an encrypted column, and sqletch follows one only from the statement's own select list")
	}
	for _, ref := range c.tree.ColumnRefs() {
		if ref.Relation || c.placed[ref.Loc] || slices.Contains(c.flow.NullTests, ref.Loc) {
			continue
		}
		if ref.Star || c.readsRow(ref) {
			if t := c.rowOf(ref); t != nil {
				c.use(ref.Loc, "name the columns", "the whole row of %s holds encrypted columns; sqletch decrypts them only as result columns of the statement's own select list", t.Name)
				continue
			}
			if c.tree.HasSetOperation() { // whose operands Relations does not list
				c.use(ref.Loc, "write the table's name or alias in front of a column, and list the columns instead of a star",
					"this can read a whole row with encrypted columns in an operand of a set operation")
				continue
			}
			if ref.Star {
				continue
			}
		}
		rd := c.read(ref)
		if len(rd.columns) == 0 {
			continue
		}
		hint := "return the column as it is, by its name, and compare or format it in Go"
		if rd.rel < 0 && !ref.InSubquery && len(ref.Fields) == 1 {
			hint = "write the table's name or alias in front of the column; " + hint
		}
		c.use(ref.Loc, hint,
			"%s is encrypted: the database sees only the stored bytes, which are different each time for one plaintext, so this expression cannot give a meaningful result", rd.columns[0].Label)
	}
}

// readsRow reports an unqualified name that the engine can read as the row
// of a relation, no column of that name being in reach.
func (c *checker) readsRow(ref dialect.ColRef) bool {
	if len(ref.Fields) != 1 || !dialect.NameReadsRow(c.profile, ref.Fields[0]) {
		return false
	}
	for _, r := range c.rels {
		for _, t := range c.tablesNamed(r.Schema, r.Table) {
			if c.colNamed(t, ref.Fields[0]) != nil {
				return false
			}
		}
	}
	for _, d := range c.tree.DeepTables() {
		for _, t := range c.tablesNamed(d.Schema, d.Name) {
			if c.tree.HasSetOperation() && c.colNamed(t, ref.Fields[0]) != nil {
				return false
			}
		}
	}
	return true
}

// rowOf returns the encrypted table whose row a star or a row reference
// can read.
func (c *checker) rowOf(ref dialect.ColRef) *cache.Table {
	match := func(name, schema, table string) *cache.Table {
		if len(ref.Fields) > 0 && c.relFold(ref.Fields[len(ref.Fields)-1]) != c.relFold(name) || table == "" {
			return nil
		}
		for _, t := range c.encryptedNamed(schema, table) {
			return t
		}
		return nil
	}
	for _, it := range ref.Scope {
		if t := match(it.Name, it.Schema, it.Table); t != nil {
			return t
		}
	}
	for _, r := range c.rels {
		name := r.Alias
		if name == "" {
			name = r.Table
		}
		if t := match(name, r.Schema, r.Table); t != nil {
			return t
		}
	}
	return nil
}

// checkSources compares what the engine says of the result columns with
// what the text says: want counts the encrypted columns that the items
// return.
func (c *checker) checkSources(desc dialect.Desc, want map[*Column]int) {
	got := map[*Column]int{}
	for _, d := range desc.Columns {
		t := c.cat.LookupOID(d.SrcRel)
		if d.SrcRel == 0 || t == nil {
			continue
		}
		col := t.ColByAtt(d.SrcAtt)
		if col == nil {
			continue
		}
		if e := c.encrypted(t, col.Name); e != nil {
			got[e]++
			continue
		}
		if r := c.related[relName(t)]; r != nil && r != t && c.kind(col) == dialect.StorageBinary {
			c.use(-1, "read "+r.Name+c.orDeclare(relName(t))+"; "+rawHint,
				"result column %q comes from %s, which returns rows of %s, and can be an encrypted column of it that is not declared", d.Name, t.Name, r.Name)
		}
	}
	for _, e := range c.columns {
		if got[e] != want[e] {
			c.use(-1, "select the column directly from its table, by its name; "+rawHint,
				"the database reports %d result columns with the values of %s, but the statement's text shows %d: sqletch cannot tell which ones to decrypt", got[e], e.Label, want[e])
		}
	}
}

// openResults plans the decryption of the result columns.
func (c *checker) openResults(desc dialect.Desc) {
	for i, d := range desc.Columns {
		t := c.cat.LookupOID(d.SrcRel)
		if d.SrcRel == 0 || t == nil {
			continue
		}
		col := t.ColByAtt(d.SrcAtt)
		if col == nil {
			continue
		}
		e := c.encrypted(t, col.Name)
		if e == nil {
			continue
		}
		u := Use{Column: e}
		for _, rc := range e.Record {
			src, ok := c.returnedRecord(rc, t, desc)
			if !ok && c.tree.Kind() != dialect.StmtInsert {
				src, ok = c.comparedRecord(rc, slices.IndexFunc(c.rels, func(r dialect.RelRef) bool {
					return slices.Contains(c.encryptedNamed(r.Schema, r.Table), t)
				}))
			}
			if !ok {
				c.refuse(diagnostics.CodeEncryptedRecord, -1,
					"return "+rc.Name+" too, or compare it with a parameter in the WHERE clause, outside of any optional block",
					"result column %q is %s, which is encrypted for the record (%s), and the statement does not give %s", d.Name, e.Label, recordNames(e), rc.Name)
				break
			}
			u.Record = append(u.Record, src)
		}
		c.plan.Results[i] = u
	}
}

func (c *checker) returnedRecord(rc RecordColumn, t *cache.Table, desc dialect.Desc) (Source, bool) {
	for i, d := range desc.Columns {
		if d.SrcRel == t.OID && d.SrcAtt == rc.col.Att && sameEncoding(rc.Kind, dialect.StorageKindOf(c.types, d.Type.OID)) {
			return Source{RecordColumn: rc, Result: i}, true
		}
	}
	return Source{}, false
}
