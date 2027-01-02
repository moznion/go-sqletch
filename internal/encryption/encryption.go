// Package encryption checks that every statement uses the encrypted columns
// of sqletch.yaml in a way that generated code can carry out: a written
// value is exactly one parameter, a read value is exactly the stored one,
// and both are bound to a record that the statement identifies. See
// docs/design/28-column-encryption.md.
//
// The check fails closed: a reference to an encrypted column that it
// cannot place is refused, never passed on as an ordinary column.
package encryption

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// Column is one encrypted column.
type Column struct {
	// Label is the column as sqletch.yaml writes it.
	Label            string
	Purpose, KeyName string
	Bytes            bool // the plaintext is []byte, not string
	Record           []RecordColumn

	table *cache.Table
	col   *cache.Column
}

// RecordColumn is one column of the record that the value is bound to.
type RecordColumn struct {
	Name string // the identifier's name, as sqletch.yaml writes it
	Kind dialect.StorageKind
	Size int // the length of a StorageFixedBinary column
	// Generated: the engine may replace a stored 0 (MySQL AUTO_INCREMENT).
	// The catalog does not tell AUTO_INCREMENT from another default, so a
	// column with any default counts.
	Generated bool

	col *cache.Column
}

// Source is where a statement gives the value of a record column: a
// parameter, or a result column when Param is "".
type Source struct {
	RecordColumn
	Param  string
	Result int
	// NonZero: the statement inserts the value, and the engine stores
	// another one for 0.
	NonZero bool
}

// Use is one encrypted value of a statement.
type Use struct {
	Column *Column
	Record []Source
}

// Plan says what generated code encrypts and decrypts for one query.
type Plan struct {
	Params  map[string]Use // by parameter name
	Results map[int]Use    // by result column
}

// Set is the encrypted columns of a run, resolved against one snapshot.
type Set struct {
	profile  dialect.LexerProfile
	frontend dialect.Frontend
	types    dialect.TypeMap
	cat      *cache.Catalog
	columns  []*Column
	raw      map[string]bool
	// related maps a relation to the encrypted tables whose rows a read of
	// it can return or a write to it can store: by inheritance, or through
	// a view.
	related map[cache.RelName]*cache.Table

	colFold, relFold func(string) string
}

// Compile resolves the `encryption` block against the catalog. Its
// findings (SQLETCH139) belong to the configuration at path. The set is nil
// when nothing is declared, and with an error.
func Compile(cfg config.Encryption, profile dialect.LexerProfile, fe dialect.Frontend, types dialect.TypeMap,
	cat *cache.Catalog, path string) (*Set, []diagnostics.Diagnostic) {

	if len(cfg.Columns) == 0 || cat == nil {
		return nil, nil
	}
	var diags []diagnostics.Diagnostic
	span := diagnostics.Span{File: path}
	bad := func(format string, args ...any) *diagnostics.Diagnostic {
		diags = append(diags, diagnostics.Errorf(diagnostics.CodeEncryptedSchema, span, format, args...))
		return &diags[len(diags)-1]
	}
	if recordsMissing(profile, cat) {
		d := bad("the committed catalog does not say which relations return the rows of an encrypted table, so a write that stores plaintext through one of them would go unnoticed")
		d.Hint = "run `sqletch generate`, which takes the snapshot again"
		return nil, diags
	}
	s := &Set{profile: profile, frontend: fe, types: types, cat: cat, raw: map[string]bool{},
		colFold: dialect.ColumnFold(profile)}
	s.relFold, _ = dialect.RelationFolds(profile)
	for _, q := range cfg.RawQueries {
		s.raw[q] = true
	}
	for _, e := range cfg.Columns {
		if c := s.resolve(e, bad); c != nil {
			if k := slices.IndexFunc(s.columns, func(o *Column) bool { return o.col == c.col }); k >= 0 {
				bad("encryption.columns: %s and %s are the same column", s.columns[k].Label, c.Label)
			}
			s.columns = append(s.columns, c)
		}
	}
	if len(s.columns) == 0 {
		return nil, diags
	}
	s.relate()
	s.agree(bad)
	if diagnostics.HasErrors(diags) {
		return nil, diags
	}
	return s, diags
}

// recordsMissing reports a snapshot taken before sqletch recorded which
// relations share rows, or what the views read.
func recordsMissing(profile dialect.LexerProfile, cat *cache.Catalog) bool {
	if cat.Inheritance < dialect.RelationsVersion(profile) {
		return true
	}
	return !cat.HasViewReads(dialect.ViewReadsVersion(profile)) &&
		slices.ContainsFunc(cat.Tables, func(t cache.Table) bool { return t.IsView })
}

func (s *Set) resolve(e config.EncryptedColumn, bad func(string, ...any) *diagnostics.Diagnostic) *Column {
	table, column, ok := e.Split()
	if !ok {
		return nil // SQLETCH301
	}
	schema, name := "", table
	if i := strings.IndexByte(table, '.'); i >= 0 {
		schema, name = table[:i], table[i+1:]
	}
	found := s.tablesNamed(schema, name)
	if len(found) != 1 {
		d := bad("encryption.columns: %s: the schema has %s", e.Column, plural(len(found), "table or view named "+table))
		if len(found) > 1 {
			d.Hint = "write the column as schema.table.column"
		}
		return nil
	}
	t := found[0]
	if t.IsView {
		bad("encryption.columns: %s: %s is a view: a write to the table behind it would store plaintext", e.Column, table).
			Hint = "declare the column of the table that the view reads"
		return nil
	}
	col := s.colNamed(t, column)
	if col == nil {
		bad("encryption.columns: %s: %s has no column %s", e.Column, table, column)
		return nil
	}
	c := &Column{Label: e.Column, Purpose: e.Purpose, KeyName: e.KeyName, Bytes: e.Type == config.PlainBytes, table: t, col: col}
	if s.kind(col) != dialect.StorageBinary {
		bad("encryption.columns: %s has the type %s, which cannot hold a stored value: it is a byte string, 45 bytes longer than the plaintext", e.Column, col.TypeName).
			Hint = "use bytea (PostgreSQL), varbinary(n) or a blob type (MySQL), or BLOB (SQLite)"
		return nil
	}
	if col.HasDefault {
		bad("encryption.columns: %s has a default, which the database would store without encryption; drop the default", e.Column)
	}
	for _, r := range e.Record {
		rc := s.colNamed(t, r)
		if rc == nil {
			bad("encryption.columns: %s: %s has no column %s to identify the record", e.Column, table, r)
			continue
		}
		rec := RecordColumn{Name: r, Kind: s.kind(rc), col: rc}
		switch rec.Kind {
		case dialect.StorageOther:
			d := bad("encryption.columns: %s: record column %s has the type %s, whose values do not identify a record by their bytes", e.Column, r, rc.TypeName)
			d.Hint = "use columns of an integer type, uuid, text, or varchar (PostgreSQL), binary or varbinary (MySQL), TEXT or BLOB (SQLite)"
			continue
		case dialect.StorageFixedBinary:
			if rec.Size = declaredLength(rc.TypeName); rec.Size == 0 {
				bad("encryption.columns: %s: record column %s: cannot read the length of its type %s", e.Column, r, rc.TypeName)
			}
		case dialect.StorageInt:
			rec.Generated = rc.HasDefault && dialect.ZeroTakesNextValue(s.profile)
		}
		c.Record = append(c.Record, rec)
	}
	return c
}

func (s *Set) kind(c *cache.Column) dialect.StorageKind {
	return dialect.StorageKindOf(s.types, c.TypeOID)
}

// declaredLength reads n of `binary(n)`; 0 when there is none.
func declaredLength(typeName string) int {
	_, rest, ok := strings.Cut(typeName, "(")
	if !ok {
		return 0
	}
	digits, _, _ := strings.Cut(rest, ")")
	n, err := strconv.Atoi(digits)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// tablesNamed returns the tables and views that a name written in a query
// or in the configuration may denote.
func (s *Set) tablesNamed(schema, name string) []*cache.Table {
	var out []*cache.Table
	for i := range s.cat.Tables {
		t := &s.cat.Tables[i]
		if s.relFold(t.Name) == s.relFold(name) && (schema == "" || s.relFold(t.Schema) == s.relFold(schema)) {
			out = append(out, t)
		}
	}
	return out
}

func (s *Set) colNamed(t *cache.Table, name string) *cache.Column {
	for i := range t.Cols {
		if s.colFold(t.Cols[i].Name) == s.colFold(name) {
			return &t.Cols[i]
		}
	}
	return nil
}

func relName(t *cache.Table) cache.RelName { return cache.RelName{Schema: t.Schema, Name: t.Name} }

// relate fills related. Relations that inheritance connects in any way
// share rows; a view returns the rows of what it reads.
func (s *Set) relate() {
	s.related = map[cache.RelName]*cache.Table{}
	for _, c := range s.columns {
		s.related[relName(c.table)] = c.table
	}
	for grown := true; grown; {
		grown = false
		add := func(n cache.RelName, t *cache.Table) {
			if s.related[n] == nil && t != nil {
				s.related[n] = t
				grown = true
			}
		}
		for _, in := range s.cat.Inherits {
			for _, p := range in.Parents {
				add(in.Child, s.related[p])
				add(p, s.related[in.Child])
			}
		}
		for i := range s.cat.Tables {
			t := &s.cat.Tables[i]
			for _, r := range t.Reads {
				add(relName(t), s.related[r])
			}
			if t.ReadsUnknown {
				add(relName(t), s.columns[0].table)
			}
		}
	}
}

// agree refuses two tables that share rows by inheritance and declare one
// column differently: a row stored through one would not open through the
// other. It refuses one purpose for two columns that are not the same one of
// such tables, whose values could then be exchanged, and a record column
// that is encrypted itself: its stored bytes are new at every write.
func (s *Set) agree(bad func(string, ...any) *diagnostics.Diagnostic) {
	from := s.cat.InheritedFrom()
	for i, a := range s.columns {
		for _, r := range a.Record {
			if slices.ContainsFunc(s.columns, func(o *Column) bool { return o.col == r.col }) {
				bad("encryption.columns: %s: record column %s is encrypted itself, so its stored value does not identify the record", a.Label, r.Name)
			}
		}
		for _, b := range s.columns[:i] {
			if a.col == b.col {
				continue // reported by Compile
			}
			ra, rb := relName(a.table), relName(b.table)
			sharedColumn := ra != rb && s.colFold(a.col.Name) == s.colFold(b.col.Name) &&
				slices.ContainsFunc(slices.Concat(from[ra], []cache.RelName{ra}),
					func(n cache.RelName) bool { return n == rb || slices.Contains(from[rb], n) })
			if a.Purpose == b.Purpose && !sharedColumn {
				bad("encryption.columns: %s and %s have the purpose %q: a value of one column would decrypt in the other, in a row with the same record values", b.Label, a.Label, a.Purpose)
			}
			if !slices.Contains(from[ra], rb) && !slices.Contains(from[rb], ra) || s.colFold(a.col.Name) != s.colFold(b.col.Name) {
				continue
			}
			same := a.Purpose == b.Purpose && a.KeyName == b.KeyName && slices.EqualFunc(a.Record, b.Record,
				func(x, y RecordColumn) bool { return x.Name == y.Name && x.Kind == y.Kind })
			if !same {
				bad("encryption.columns: %s and %s hold the same rows, but their purpose, key_name or record differ, so a value stored through one cannot be read through the other", b.Label, a.Label)
			}
		}
	}
}

func plural(n int, what string) string {
	if n == 0 {
		return "no " + what
	}
	return fmt.Sprintf("%d relations that can be the %s", n, what)
}
