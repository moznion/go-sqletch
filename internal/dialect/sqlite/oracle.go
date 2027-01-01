package sqlite

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	sqlite3 "github.com/ncruces/go-sqlite3"
	rsql "github.com/rqlite/sql"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// Oracle is the sqlite3_prepare-backed type oracle over the in-process
// engine (ncruces/go-sqlite3: the real SQLite compiled to WASM, run
// under wazero — pure Go, nothing external). Preparing compiles the
// statement through SQLite's planner, so prepare alone is both the
// parse and the plan check; EXPLAIN QUERY PLAN adds the human-readable
// plan. Result columns are typed by declared type through the affinity
// rules; expression columns have no declared type (SQLite returns
// NULL) and stay zero-typed — the pipeline fills them from mandatory
// `-- @column` annotations. Parameter slots are never typed by SQLite;
// `-- @param` annotations are mandatory (Tier 2).
type Oracle struct {
	conn *sqlite3.Conn
	cat  *cache.Catalog // lazy snapshot for source-column resolution
	// guard forbids file-naming statements (ATTACH, VACUUM INTO, …) on
	// conn: the engine runs in-process over the host filesystem, so a
	// template must not reach outside the project either (F15).
	guard    *Guard
	guardErr error
}

// NewOracle restricts conn (see Restrict) and wraps it. A failure to
// install the restriction is reported by every later call — the oracle
// never runs unrestricted.
func NewOracle(conn *sqlite3.Conn) *Oracle {
	g, err := Restrict(conn)
	return &Oracle{conn: conn, guard: g, guardErr: err}
}

// prepareOne prepares sql and rejects trailing statements. A tail made
// up only of whitespace, extra semicolons, and comments is legal: the
// template scanner preserves post-`;` comments in the skeleton, so a
// rendering like `SELECT 1; -- note` must not be read as two statements.
func (o *Oracle) prepareOne(sql string) (*sqlite3.Stmt, error) {
	if o.guardErr != nil {
		return nil, o.guardErr
	}
	o.guard.reset()
	stmt, tail, err := o.conn.Prepare(sql)
	if err != nil {
		oe := toOracleError(sql, err)
		if r := o.guard.take(); r != nil {
			pos := -1
			if e, ok := oe.(*dialect.OracleError); ok {
				pos = e.Pos
			}
			return nil, &dialect.OracleError{Pos: pos, Msg: r.Error() + "; a query may read and write only the schema's own tables"}
		}
		return nil, oe
	}
	if tailHasStatement(tail) {
		_ = stmt.Close()
		return nil, &dialect.OracleError{Pos: -1, Msg: "multiple statements in one query"}
	}
	return stmt, nil
}

// tailHasStatement reports whether tail carries anything beyond
// whitespace, semicolons, and comments — i.e. a genuine second
// statement. A tail that fails to lex cleanly is treated conservatively
// as a statement (rejected), preserving the strict behaviour for
// pathological input while accepting ordinary trailing comments.
func tailHasStatement(tail string) bool {
	src := []byte(tail)
	prof := Profile{}
	pos := 0
	for {
		tok, err := prof.NextToken(src, pos)
		if err != nil {
			return true
		}
		if tok.Kind == dialect.KindEOF {
			return false
		}
		pos = tok.End
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment,
			dialect.KindBlockComment, dialect.KindSemicolon:
			continue
		}
		return true
	}
}

func (o *Oracle) Describe(ctx context.Context, sql string) (dialect.Desc, error) {
	if err := ctx.Err(); err != nil {
		return dialect.Desc{}, err
	}
	stmt, err := o.prepareOne(sql)
	if err != nil {
		return dialect.Desc{}, err
	}
	defer func() { _ = stmt.Close() }()

	cat, err := o.catalog(ctx)
	if err != nil {
		return dialect.Desc{}, err
	}
	desc := dialect.Desc{}
	if n := stmt.BindCount(); n > 0 {
		// Untyped by SQLite; annotation-filled downstream.
		desc.Params = make([]dialect.TypeRef, n)
	}
	for i := 0; i < stmt.ColumnCount(); i++ {
		col := dialect.ColumnDesc{Name: stmt.ColumnName(i)}
		if tr, ok := AffinityRef(stmt.ColumnDeclType(i)); ok {
			col.Type = tr
		}
		if tbl, org := stmt.ColumnTableName(i), stmt.ColumnOriginName(i); tbl != "" && org != "" {
			if t := cat.Lookup(tbl); t != nil {
				if c := t.Col(org); c != nil {
					col.SrcRel, col.SrcAtt = t.OID, c.Att
				}
			}
		}
		desc.Columns = append(desc.Columns, col)
	}
	return desc, nil
}

// Plan prepares EXPLAIN QUERY PLAN and steps it: preparing already
// runs SQLite's planner, stepping surfaces any late errors. Unbound
// parameters are NULL by SQLite's rules — no data is touched.
func (o *Oracle) Plan(ctx context.Context, sql string) error {
	_, err := o.planRows(ctx, sql)
	return err
}

// PlanText returns the EXPLAIN QUERY PLAN detail rows.
func (o *Oracle) PlanText(ctx context.Context, sql string) (string, error) {
	rows, err := o.planRows(ctx, sql)
	if err != nil {
		return "", err
	}
	return strings.Join(rows, "\n") + "\n", nil
}

// explainQueryPlanPrefix wraps a rendering for EXPLAIN QUERY PLAN. SQLite
// error offsets are relative to the prepared (prefixed) string, so
// plan-stage diagnostics subtract its length to become rendering-relative
// (see dialect.ShiftOracleErrPos).
const explainQueryPlanPrefix = "EXPLAIN QUERY PLAN "

func (o *Oracle) planRows(ctx context.Context, sql string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prefixed := explainQueryPlanPrefix + sql
	stmt, err := o.prepareOne(prefixed)
	if err != nil {
		return nil, dialect.ShiftOracleErrPos(err, len(explainQueryPlanPrefix))
	}
	defer func() { _ = stmt.Close() }()
	var rows []string
	for stmt.Step() {
		// id, parent, notused, detail
		rows = append(rows, stmt.ColumnText(3))
	}
	if err := stmt.Err(); err != nil {
		// The statement was prepared from the prefixed string, so the
		// error offset is measured against it; strip the prefix so the
		// span lands in the rendering.
		return nil, dialect.ShiftOracleErrPos(toOracleError(prefixed, err), len(explainQueryPlanPrefix))
	}
	return rows, nil
}

// Snapshot dumps the main database's tables. SQLite has no OIDs;
// tables get stable synthetic ones (1-based in name order), and column
// att numbers are pragma cid+1.
func (o *Oracle) Snapshot(ctx context.Context) (*cache.Catalog, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rels, err := o.relations()
	if err != nil {
		return nil, err
	}
	cat := &cache.Catalog{}
	for i, rel := range rels {
		tbl := cache.Table{Schema: "main", Name: rel.name, OID: uint32(len(cat.Tables) + 1), IsView: rel.isView}
		if rels[i].rowidAlias, err = o.tableColumns(rel.name, &tbl); err != nil {
			return nil, err
		}
		switch rel.kind {
		case relView, relVirtual:
		case relTable, relShadow: // a user's own table can have a shadow table's name
			replaces, known := replacesOnConflict(rel.sql)
			tbl.ConflictReplace, tbl.ConflictUnknown = replaces, !known
		default:
			tbl.ConflictUnknown = true
		}
		cat.Tables = append(cat.Tables, tbl)
	}
	setViewReads(cat, rels)
	cat.Inheritance = Profile{}.RelationsVersion()
	return cat, nil
}

// setViewReads records what each view reads (cache.Table.Reads). SQLite
// keeps no dependency catalog, so the names come from the view's stored
// CREATE VIEW text; a body this frontend cannot parse is unknown. A virtual
// table can return the rows of other relations too, which its stored
// statement says, and its shadow tables hold what it indexes: each of them
// reads the virtual table.
func setViewReads(cat *cache.Catalog, rels []relInfo) {
	// SQLite resolves relation names ASCII-case-insensitively: spell a
	// name the way the catalog does, so that a view over a view is
	// followed.
	canon := map[string]string{}
	at := map[string]int{}
	for i, t := range cat.Tables {
		canon[dialect.ASCIILower(t.Name)] = t.Name
		at[dialect.ASCIILower(t.Name)] = i
	}
	direct := map[uint32][]cache.RelName{}
	unknown := map[uint32]bool{}
	for i, rel := range rels {
		oid := cat.Tables[i].OID
		switch rel.kind {
		case relVirtual:
			vt, ok := parseVirtualTable(rel.sql)
			for _, name := range vt.reads {
				j, found := at[dialect.ASCIILower(name)]
				if !found {
					ok = false // an internal table, or none
					continue
				}
				direct[oid] = append(direct[oid], cache.RelName{Schema: "main", Name: cat.Tables[j].Name})
				if vt.content != "" && rels[j].holdsRowid(vt.contentRowid) {
					cat.Tables[i].ContentRowid = &cache.ContentRowid{Table: direct[oid][0], Columns: rels[j].rowidNames()}
				}
			}
			if !ok {
				unknown[oid] = true
			}
			continue
		case relShadow:
			// The engine takes the part before the last underscore for
			// the name of the virtual table.
			owner, found := at[dialect.ASCIILower(rel.name[:max(strings.LastIndexByte(rel.name, '_'), 0)])]
			if !found || rels[owner].kind != relVirtual {
				unknown[oid] = true
				continue
			}
			direct[oid] = []cache.RelName{{Schema: "main", Name: cat.Tables[owner].Name}}
			continue
		case relTable, relView:
		default:
			unknown[oid] = true
			continue
		}
		if !rel.isView {
			continue
		}
		refs, ok := viewBodyTables(rel.sql)
		if !ok {
			unknown[oid] = true
			continue
		}
		for _, r := range refs {
			n := cache.RelName{Schema: r.Schema, Name: r.Name}
			if c, found := canon[dialect.ASCIILower(r.Name)]; found && (r.Schema == "" || dialect.ASCIILower(r.Schema) == "main") {
				n = cache.RelName{Schema: "main", Name: c}
			} else if r.Call {
				continue // a table-valued function (json_each), no relation
			}
			direct[oid] = append(direct[oid], n)
		}
	}
	cat.SetViewReads(direct, unknown)
	cat.SetViewReadsVersion(Profile{}.ViewReadsVersion())
}

// viewBodyTables returns every relation name the SELECT of a CREATE
// VIEW statement mentions, subqueries and CTE bodies included.
func viewBodyTables(createSQL string) ([]dialect.TableRef, bool) {
	parsed, err := Frontend{}.Parse(createSQL)
	if err != nil {
		return nil, false
	}
	t, ok := parsed.(*tree)
	if !ok || len(t.stmts) != 1 {
		return nil, false
	}
	cv, ok := t.stmts[0].(*rsql.CreateViewStatement)
	if !ok || cv.Select == nil {
		return nil, false
	}
	w := &tableWalker{}
	w.walkSelect(cv.Select)
	return w.out, true
}

// relInfo is one queryable relation and whether it is a view. A view's
// result columns are attributed THROUGH to base tables by SQLite, so
// the nullability analyzer must know which relations are views (see
// cache.Table.IsView).
type relInfo struct {
	name   string
	isView bool
	sql    string // the stored CREATE statement
	kind   string // the engine's type of the relation: relVirtual, …
	// What names the rowid: the INTEGER PRIMARY KEY column, or "", and
	// whether `rowid` does (the table has one and no column of that name).
	rowidAlias string
	rowid      bool
}

// Types that PRAGMA table_list reports.
const (
	relTable   = "table"
	relView    = "view"
	relVirtual = "virtual"
	relShadow  = "shadow"
)

// rowidNames lists the names that stand for the rowid of an ordinary table.
func (r relInfo) rowidNames() []string {
	var out []string
	if r.kind != relTable {
		return nil
	}
	if r.rowidAlias != "" {
		out = append(out, r.rowidAlias)
	}
	if r.rowid {
		out = append(out, "rowid")
	}
	return out
}

func (r relInfo) holdsRowid(column string) bool {
	return slices.ContainsFunc(r.rowidNames(), func(n string) bool { return dialect.ASCIIEqualFold(n, column) })
}

// The engine reserves names that begin with "sqlite_" (ASCII
// case-insensitively) for its own tables. The underscore must be
// escaped: a bare one matches any character, which dropped a user's
// table or view named sqliteX from the catalog, and with it the chain
// from a view over it to the tables behind (design 14 §16).
func (o *Oracle) relations() ([]relInfo, error) {
	type listed struct {
		kind         string
		withoutRowid bool
	}
	list := map[string]listed{}
	if err := o.pragma("table_list", func(stmt *sqlite3.Stmt) { // schema, name, type, ncol, wr, strict
		list[stmt.ColumnText(1)] = listed{stmt.ColumnText(2), stmt.ColumnInt(4) != 0}
	}); err != nil {
		return nil, err
	}
	stmt, err := o.prepareOne(`SELECT name, type, sql FROM main.sqlite_master
WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	var rels []relInfo
	for stmt.Step() {
		l := list[stmt.ColumnText(0)]
		rels = append(rels, relInfo{name: stmt.ColumnText(0), isView: stmt.ColumnText(1) == "view", sql: stmt.ColumnText(2),
			kind: l.kind, rowid: !l.withoutRowid})
	}
	if err := stmt.Err(); err != nil {
		return nil, err
	}
	for i := range rels {
		if err := o.relationPragma("table_xinfo", rels[i].name, func(stmt *sqlite3.Stmt) { // cid, name, …
			if dialect.ASCIILower(stmt.ColumnText(1)) == "rowid" {
				rels[i].rowid = false
			}
		}); err != nil {
			return nil, err
		}
	}
	return rels, nil
}

// relationPragma is pragma about one relation of the main database. The
// name is always passed: the engine accepts an empty one.
func (o *Oracle) relationPragma(name, relation string, row func(*sqlite3.Stmt)) error {
	return o.pragma(name+"('"+strings.ReplaceAll(relation, "'", "''")+"')", row)
}

// pragma calls row for every row of a pragma, with its argument, about the
// main database. It is always the PRAGMA statement: in a query, a table of
// the schema named pragma_… takes the place of the table-valued function.
func (o *Oracle) pragma(call string, row func(*sqlite3.Stmt)) error {
	stmt, err := o.prepareOne("PRAGMA main." + call)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for stmt.Step() {
		row(stmt)
	}
	return stmt.Err()
}

// tableColumns appends the columns of table to out and returns the name of
// the one that is the rowid, or "".
func (o *Oracle) tableColumns(table string, out *cache.Table) (rowid string, err error) {
	// Only a genuine rowid alias gets the implicit-NOT-NULL and
	// auto-assigned (defaulted) treatment below, and `pragma table_info`
	// alone cannot tell one apart. `INTEGER PRIMARY KEY DESC` is NOT a
	// rowid alias (SQLite datatype3 §2.4.2 — DESC disables the alias),
	// and `table_info.pk` is the 1-based position WITHIN the primary
	// key, so the first INTEGER column of a composite `PRIMARY KEY(a,b)`
	// also reports pk==1. Both would be wrongly narrowed to NOT NULL —
	// SQLite lets a non-alias PRIMARY KEY column hold NULL — and a
	// WITHOUT ROWID table has no auto rowid, so HasDefault must stay
	// false or an INSERT that omits the column verifies offline yet
	// fails NOT NULL on the engine.
	//
	// The reliable discriminator: SQLite materializes every one of those
	// non-alias primary keys as a real `origin='pk'` index (a rowid
	// alias never gets one). So a column is a rowid alias iff it is a
	// single INTEGER PRIMARY KEY column (pk==1, INTEGER affinity) AND the
	// table has no `origin='pk'` index — which at once excludes DESC,
	// composite, and WITHOUT ROWID primary keys.
	hasPKIndex, err := o.hasPrimaryKeyIndex(table)
	if err != nil {
		return "", err
	}
	att := int16(0)
	err = o.relationPragma("table_info", table, func(stmt *sqlite3.Stmt) { // cid, name, type, notnull, dflt_value, pk
		att++
		name := stmt.ColumnText(1)
		declType := stmt.ColumnText(2)
		notNull := stmt.ColumnInt(3) != 0
		hasDefault := stmt.ColumnType(4) != sqlite3.NULL
		pk := stmt.ColumnInt(5)
		typOID := uint32(0)
		if tr, ok := AffinityRef(declType); ok {
			typOID = tr.OID
		}
		// A single INTEGER PRIMARY KEY in a rowid table is the rowid
		// alias: implicitly NOT NULL and auto-assigned (counts as
		// defaulted). The pk index guards against DESC/composite/WITHOUT
		// ROWID false positives (see the discriminator above).
		rowidAlias := pk == 1 && typOID == TypeInteger && !hasPKIndex
		out.Cols = append(out.Cols, cache.Column{
			Name: name, Att: att, TypeOID: typOID, TypeName: declType,
			NotNull:    notNull || rowidAlias,
			HasDefault: hasDefault || rowidAlias,
		})
		if rowidAlias {
			rowid = name
		}
	})
	return rowid, err
}

// hasPrimaryKeyIndex reports whether the table has a materialized
// `origin='pk'` index. SQLite creates one for every primary key that is
// NOT a rowid alias — a composite key, a WITHOUT ROWID key, a DESC
// single key, or a non-INTEGER single key — and never for the rowid
// alias itself, so its absence is the signal that a single INTEGER
// PRIMARY KEY really is the rowid.
func (o *Oracle) hasPrimaryKeyIndex(table string) (bool, error) {
	found := false
	err := o.relationPragma("index_list", table, func(stmt *sqlite3.Stmt) { // seq, name, unique, origin, partial
		found = found || stmt.ColumnText(3) == "pk"
	})
	return found, err
}

func (o *Oracle) ServerVersion(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	stmt, err := o.prepareOne("SELECT sqlite_version()")
	if err != nil {
		return "", err
	}
	defer func() { _ = stmt.Close() }()
	if !stmt.Step() {
		return "", fmt.Errorf("sqlite_version returned no row: %w", stmt.Err())
	}
	return stmt.ColumnText(0), nil
}

func (o *Oracle) catalog(ctx context.Context) (*cache.Catalog, error) {
	if o.cat == nil {
		cat, err := o.Snapshot(ctx)
		if err != nil {
			return nil, err
		}
		o.cat = cat
	}
	return o.cat, nil
}

func toOracleError(sql string, err error) error {
	if se, ok := errors.AsType[*sqlite3.Error](err); ok {
		pos := -1
		// Error.SQL() is the query text FROM the error offset.
		if tail := se.SQL(); tail != "" && strings.HasSuffix(sql, tail) {
			pos = len(sql) - len(tail)
		}
		return &dialect.OracleError{Pos: pos, Msg: se.Error()}
	}
	return &dialect.OracleError{Pos: -1, Msg: err.Error()}
}
