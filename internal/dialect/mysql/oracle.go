package mysql

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/go-mysql-org/go-mysql/client"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// Oracle is the COM_STMT_PREPARE-backed type oracle. Preparing never
// executes; result-column metadata (name, type, source table/column)
// is reliable, while parameter metadata is not typed by the protocol —
// Desc.Params entries stay zero and the pipeline fills them from the
// mandatory `-- @param` annotations.
//
// Plan prepares `EXPLAIN <sql>` and executes it with every parameter
// bound to NULL: executing an EXPLAIN plans the statement without
// touching data, which surfaces optimizer-stage errors that a bare
// prepare cannot see.
type Oracle struct {
	conn *client.Conn
	cat  *cache.Catalog // lazy snapshot for source-column resolution
}

func NewOracle(conn *client.Conn) *Oracle { return &Oracle{conn: conn} }

func (o *Oracle) Describe(ctx context.Context, sql string) (dialect.Desc, error) {
	if err := ctx.Err(); err != nil {
		return dialect.Desc{}, err
	}
	stmt, err := o.conn.Prepare(sql)
	if err != nil {
		return dialect.Desc{}, toOracleError(err)
	}
	defer func() { _ = stmt.Close() }()

	cat, err := o.catalog(ctx)
	if err != nil {
		return dialect.Desc{}, err
	}
	desc := dialect.Desc{}
	if n := stmt.ParamNum(); n > 0 {
		// Untyped by the protocol; annotation-filled downstream.
		desc.Params = make([]dialect.TypeRef, n)
	}
	fields, err := stmt.GetColumnFields()
	if err != nil {
		return dialect.Desc{}, toOracleError(err)
	}
	for _, f := range fields {
		col := dialect.ColumnDesc{Name: string(f.Name), Type: refFromField(f)}
		if len(f.OrgTable) > 0 && len(f.OrgName) > 0 {
			if tb := cat.Lookup(string(f.OrgTable)); tb != nil {
				if c := tb.Col(string(f.OrgName)); c != nil {
					col.SrcRel, col.SrcAtt = tb.OID, c.Att
				}
			}
		}
		desc.Columns = append(desc.Columns, col)
	}
	return desc, nil
}

func (o *Oracle) Plan(ctx context.Context, sql string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stmt, err := o.conn.Prepare("EXPLAIN " + sql)
	if err != nil {
		return toOracleError(err)
	}
	defer func() { _ = stmt.Close() }()
	args := make([]any, stmt.ParamNum()) // every parameter NULL
	res, err := stmt.Execute(args...)
	if err != nil {
		return toOracleError(err)
	}
	res.Close()
	return nil
}

// PlanText returns the EXPLAIN FORMAT=TREE output for explain
// --analyze, parameters bound to NULL.
func (o *Oracle) PlanText(ctx context.Context, sql string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	stmt, err := o.conn.Prepare("EXPLAIN FORMAT=TREE " + sql)
	if err != nil {
		return "", toOracleError(err)
	}
	defer func() { _ = stmt.Close() }()
	args := make([]any, stmt.ParamNum())
	res, err := stmt.Execute(args...)
	if err != nil {
		return "", toOracleError(err)
	}
	defer res.Close()
	var b strings.Builder
	for i := range res.Values {
		s, err := res.GetString(i, 0)
		if err != nil {
			return "", err
		}
		b.WriteString(s)
		b.WriteByte('\n')
	}
	return b.String(), nil
}

const snapshotQuery = `
SELECT c.table_name,
       c.ordinal_position,
       c.column_name,
       c.column_type,
       (c.is_nullable = 'NO') AS not_null,
       (c.column_default IS NOT NULL
        OR c.extra LIKE '%auto_increment%'
        OR c.extra LIKE '%DEFAULT_GENERATED%') AS has_default,
       (t.table_type = 'VIEW') AS is_view,
       COALESCE(c.collation_name, '') AS collation,
       (c.extra LIKE '%auto_increment%') AS auto_increment
FROM information_schema.columns AS c
JOIN information_schema.tables AS t
  ON t.table_schema = c.table_schema AND t.table_name = c.table_name
WHERE c.table_schema = DATABASE()
ORDER BY BINARY c.table_name, c.ordinal_position`

// Snapshot dumps the current database's columns. MySQL has no OIDs;
// tables get stable synthetic ones (1-based in table-name order, the
// query's ORDER BY), and column att numbers are ordinal positions.
//
// The ORDER BY sorts table_name as BINARY (raw byte order) rather than
// under information_schema's default case-insensitive collation. That
// makes the synthetic OID assignment byte-identical to the native
// catalog builder (internal/dialect/mysql/nativecatalog.go), which
// orders names with Go's sort.Strings — a byte-wise comparison. Under
// the collation default the two backends assigned different OIDs to
// mixed-case schemas (e.g. "Zebra" vs "apple": collation → apple,
// Zebra; bytes → Zebra, apple), silently violating the hard
// byte-identity-across-backends invariant (design 15 §3). BINARY is
// used instead of a COLLATE clause because table_name may be utf8mb3
// on some servers, for which a utf8mb4 collation name is rejected.
func (o *Oracle) Snapshot(ctx context.Context) (*cache.Catalog, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res, err := o.conn.Execute(snapshotQuery)
	if err != nil {
		return nil, toOracleError(err)
	}
	defer res.Close()

	schema, err := o.schemaName()
	if err != nil {
		return nil, err
	}
	cat := &cache.Catalog{}
	var cur *cache.Table
	tm := TypeMap{}
	for i := range res.Values {
		tbl, err1 := res.GetString(i, 0)
		ord, err2 := res.GetInt(i, 1)
		col, err3 := res.GetString(i, 2)
		typ, err4 := res.GetString(i, 3)
		notNull, err5 := res.GetInt(i, 4)
		hasDef, err6 := res.GetInt(i, 5)
		isView, err7 := res.GetInt(i, 6)
		coll, err8 := res.GetString(i, 7)
		autoInc, err9 := res.GetInt(i, 8)
		if err := errors.Join(err1, err2, err3, err4, err5, err6, err7, err8, err9); err != nil {
			return nil, fmt.Errorf("snapshot row %d: %w", i, err)
		}
		// go-mysql's GetString is zero-copy over pooled row buffers;
		// anything retained past res.Close() must own its bytes, or a
		// later query on the connection rewrites the catalog in place.
		tbl, col, typ = strings.Clone(tbl), strings.Clone(col), strings.Clone(typ)
		coll = strings.Clone(coll)
		if cur == nil || cur.Name != tbl {
			cat.Tables = append(cat.Tables, cache.Table{
				Schema: schema, Name: tbl, OID: uint32(len(cat.Tables) + 1),
				IsView: isView != 0,
			})
			cur = &cat.Tables[len(cat.Tables)-1]
		}
		typOID := uint32(0)
		if tr, ok := tm.TypeByName(typ); ok {
			typOID = tr.OID
		}
		att, err := snapshotAtt(tbl, col, ord)
		if err != nil {
			return nil, err
		}
		cur.Cols = append(cur.Cols, cache.Column{
			Name: col, Att: att, TypeOID: typOID, TypeName: typ,
			NotNull: notNull != 0, HasDefault: hasDef != 0, Collation: coll,
			AutoIncrement: autoInc != 0,
		})
	}
	if err := o.viewReads(cat); err != nil {
		return nil, err
	}
	if err := o.mergeMembers(cat, schema); err != nil {
		return nil, err
	}
	keepMergeCollations(cat)
	cat.Inheritance = Profile{}.RelationsVersion()
	return cat, nil
}

// mergeTablesQuery lists the MERGE tables of the current database.
const mergeTablesQuery = `
SELECT table_name
FROM information_schema.tables
WHERE table_schema = DATABASE() AND engine = 'MRG_MYISAM'
ORDER BY BINARY table_name`

// erWrongMRGTable (ER_WRONG_MRG_TABLE) says that a MERGE table cannot be
// opened because of a member; no statement can read it either.
const erWrongMRGTable = 1168

// mergeMembers records the members of each MERGE table. A MERGE table
// stores nothing: it returns, and writes, the rows of the tables in its
// UNION list, as a PostgreSQL parent returns its children's rows, so each
// member is recorded as inheriting from it (cache.Catalog.Inherits). Only
// SHOW CREATE TABLE prints the list. It also prints the columns that
// information_schema hides from the account (cache.Table.ColumnsHidden).
func (o *Oracle) mergeMembers(cat *cache.Catalog, schema string) error {
	res, err := o.conn.Execute(mergeTablesQuery)
	if err != nil {
		return toOracleError(err)
	}
	var names []string
	for i := range res.Values {
		name, err := res.GetString(i, 0)
		if err != nil {
			res.Close()
			return fmt.Errorf("MERGE tables row %d: %w", i, err)
		}
		names = append(names, strings.Clone(name)) // GetString aliases pooled buffers
	}
	res.Close()
	direct := map[cache.RelName][]cache.RelName{}
	for _, name := range names {
		ddl, err := o.showCreateTable(name)
		if me, ok := errors.AsType[*gomysql.MyError](err); ok && me.Code == erWrongMRGTable {
			continue
		}
		if err != nil {
			return fmt.Errorf("read the members of MERGE table %q: %w", name, toOracleError(err))
		}
		columns, members, err := mergeUnion(ddl, schema)
		if err != nil {
			return fmt.Errorf("read the members of MERGE table %q: %w", name, err)
		}
		if t := cat.LookupQualified(schema, name); t != nil {
			t.ColumnsHidden = len(t.Cols) != columns
		}
		for _, m := range members {
			direct[m] = append(direct[m], cache.RelName{Schema: schema, Name: name})
		}
	}
	if len(direct) > 0 {
		cat.SetInherits(direct)
	}
	return nil
}

// keepMergeCollations clears the collations of every table that is neither
// a MERGE table nor a member of one (cache.Column.Collation).
func keepMergeCollations(cat *cache.Catalog) {
	merge := map[cache.RelName]bool{}
	for _, in := range cat.Inherits {
		merge[in.Child] = true
		for _, p := range in.Parents {
			merge[p] = true
		}
	}
	for i := range cat.Tables {
		t := &cat.Tables[i]
		if merge[cache.RelName{Schema: t.Schema, Name: t.Name}] {
			continue
		}
		for j := range t.Cols {
			t.Cols[j].Collation = ""
		}
	}
}

func (o *Oracle) showCreateTable(name string) (string, error) {
	res, err := o.conn.Execute("SHOW CREATE TABLE `" + strings.ReplaceAll(name, "`", "``") + "`")
	if err != nil {
		return "", err
	}
	defer res.Close()
	ddl, err := res.GetString(0, 1)
	return strings.Clone(ddl), err
}

// keyWords start the entries of a column list that are no columns. All of
// them are reserved: the server quotes a column of such a name.
var keyWords = []string{"PRIMARY", "UNIQUE", "KEY", "INDEX", "FULLTEXT", "SPATIAL", "CONSTRAINT", "CHECK", "FOREIGN"}

// mergeUnion returns the number of columns in a MERGE table's SHOW CREATE
// TABLE text and the tables of its UNION option. The table options follow
// the parenthesis that closes the column list; the text is read by tokens,
// because a name can hold a line break or a parenthesis. An unqualified
// member belongs to schema. A text without a closed column list, and
// anything else after UNION than the printed form, is an error: a member
// that is not recorded would be read unscoped.
func mergeUnion(ddl, schema string) (int, []cache.RelName, error) {
	src, prof := []byte(ddl), Profile{}
	var toks []string // of the table options
	union := -1
	depth, options := 0, false
	columns, item := 0, false // item: the next token starts an entry of the list
	for pos := 0; ; {
		if !options && strings.HasPrefix(ddl[pos:], "/*!") {
			// The lexer refuses executable comments. In the column list the
			// server prints only attributes in them (`/*!80000 INVISIBLE */`).
			n := strings.Index(ddl[pos:], "*/")
			if n < 0 {
				return columns, nil, fmt.Errorf("unterminated comment in %q", ddl)
			}
			pos += n + len("*/")
			continue
		}
		tok, err := prof.NextToken(src, pos)
		if err != nil {
			return columns, nil, fmt.Errorf("SHOW CREATE TABLE text %q: %w", ddl, err)
		}
		if tok.Kind == dialect.KindEOF {
			break
		}
		text := string(src[tok.Start:tok.End])
		pos = tok.End
		if !options {
			switch tok.Kind {
			case dialect.KindLParen:
				depth++
				item = depth == 1
			case dialect.KindRParen:
				depth--
				options = depth == 0
			case dialect.KindComma:
				item = depth == 1
			case dialect.KindWhitespace:
			default:
				if item && (tok.Kind != dialect.KindIdent || !slices.Contains(keyWords, dialect.ASCIIUpper(text))) {
					columns++
				}
				item = false
			}
			continue
		}
		switch tok.Kind {
		case dialect.KindWhitespace:
			continue
		case dialect.KindQuotedIdent:
			text = "`" + strings.ReplaceAll(text[1:len(text)-1], "``", "`")
		case dialect.KindIdent:
			if union < 0 && dialect.ASCIIEqualFold(text, "UNION") {
				union = len(toks)
			}
			text = "`" + text
		}
		toks = append(toks, text)
	}
	if !options {
		return columns, nil, fmt.Errorf("no closed column list in %q", ddl)
	}
	if union < 0 {
		return columns, nil, nil // no member
	}
	bad := fmt.Errorf("unexpected UNION option in %q", ddl)
	rest := toks[union+1:]
	next := func() string {
		if len(rest) == 0 {
			return ""
		}
		t := rest[0]
		rest = rest[1:]
		return t
	}
	if next() != "=" || next() != "(" {
		return columns, nil, bad
	}
	var out []cache.RelName
	for {
		name, ok := strings.CutPrefix(next(), "`")
		if !ok {
			return columns, nil, bad
		}
		m := cache.RelName{Schema: schema, Name: name}
		sep := next()
		if sep == "." {
			if m.Name, ok = strings.CutPrefix(next(), "`"); !ok {
				return columns, nil, bad
			}
			m.Schema, sep = name, next()
		}
		out = append(out, m)
		switch sep {
		case ",":
		case ")":
			return columns, out, nil
		default:
			return columns, nil, bad
		}
	}
}

// viewReadsQuery lists the tables and views each view of the current
// database names (information_schema.VIEW_TABLE_USAGE, MySQL 8.0.13+).
const viewReadsQuery = `
SELECT view_name, table_schema, table_name, table_schema = DATABASE()
FROM information_schema.view_table_usage
WHERE view_schema = DATABASE()
ORDER BY BINARY view_name, BINARY table_schema, BINARY table_name`

// viewDefinitionsQuery lists the body of each view of the current
// database, empty where the account may not see it. The server writes
// every base table and view in it with its database; a bare name is a
// CTE's.
const viewDefinitionsQuery = `
SELECT table_name, view_definition, DATABASE()
FROM information_schema.views
WHERE table_schema = DATABASE()`

// viewDefinitions returns the body of each view the account may see.
func (o *Oracle) viewDefinitions() ([]viewDefinition, error) {
	res, err := o.conn.Execute(viewDefinitionsQuery)
	if err != nil {
		return nil, toOracleError(err)
	}
	defer res.Close()
	var out []viewDefinition
	for i := range res.Values {
		view, err1 := res.GetString(i, 0)
		body, err2 := res.GetString(i, 1)
		schema, err3 := res.GetString(i, 2)
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, fmt.Errorf("view definitions row %d: %w", i, err)
		}
		// GetString aliases pooled buffers (see Snapshot).
		out = append(out, viewDefinition{view: strings.Clone(view), body: strings.Clone(body), schema: strings.Clone(schema)})
	}
	return out, nil
}

// viewReads records what each view of cat reads (cache.Table.Reads).
// A catalog without views asks the server nothing. The server hides the
// usage rows of a view from an account without SHOW VIEW on it, and a row
// that names a table from an account without any privilege on that table,
// so the views' bodies complete the rows (completeReads).
func (o *Oracle) viewReads(cat *cache.Catalog) error {
	views := map[string]uint32{}
	for _, t := range cat.Tables {
		if t.IsView {
			views[t.Name] = t.OID
		}
	}
	if len(views) == 0 {
		return nil
	}
	res, err := o.conn.Execute(viewReadsQuery)
	if err != nil {
		return toOracleError(err)
	}
	defer res.Close()
	var usage []viewUsage
	for i := range res.Values {
		view, err1 := res.GetString(i, 0)
		schema, err2 := res.GetString(i, 1)
		name, err3 := res.GetString(i, 2)
		local, err4 := res.GetInt(i, 3)
		if err := errors.Join(err1, err2, err3, err4); err != nil {
			return fmt.Errorf("view reads row %d: %w", i, err)
		}
		// GetString aliases pooled buffers (see Snapshot).
		usage = append(usage, viewUsage{view: strings.Clone(view), schema: strings.Clone(schema), name: strings.Clone(name), local: local != 0})
	}
	direct, unknown := viewReadsOf(views, usage)
	defs, err := o.viewDefinitions()
	if err != nil {
		return err
	}
	fold, err := o.foldsTableNames()
	if err != nil {
		return err
	}
	completeReads(cat, fold, views, defs, direct, unknown)
	cat.SetViewReads(direct, unknown)
	cat.SetViewReadsVersion(Profile{}.ViewReadsVersion())
	return nil
}

// foldsTableNames reports whether the server compares table and database
// names without case (lower_case_table_names 1 and 2).
func (o *Oracle) foldsTableNames() (bool, error) {
	res, err := o.conn.Execute("SELECT @@lower_case_table_names")
	if err != nil {
		return false, toOracleError(err)
	}
	defer res.Close()
	n, err := res.GetInt(0, 0)
	return n != 0, err
}

// viewDefinition is the body of one view of the database schema.
type viewDefinition struct{ view, body, schema string }

// completeReads adds to direct the relations the views' bodies name. A
// view is unknown when its body is hidden or cannot be read whole, or
// names a relation that cat does not hold: another database's, or one
// hidden from the account. Such a relation can be a view. fold is
// foldsTableNames.
func completeReads(cat *cache.Catalog, fold bool, views map[string]uint32, defs []viewDefinition, direct map[uint32][]cache.RelName, unknown map[uint32]bool) {
	may, _ := dialect.RelationFolds(Profile{})
	// The body keeps the case a name was written in, which can differ
	// from the catalog's where the server compares names without case.
	// Elsewhere such a name is another relation's.
	held := map[string]cache.RelName{}
	if fold {
		for _, t := range cat.Tables {
			held[may(t.Name)] = cache.RelName{Schema: t.Schema, Name: t.Name}
		}
	}
	seen := map[uint32]bool{}
	for _, d := range defs {
		oid, ok := views[d.view]
		if !ok || d.body == "" {
			continue
		}
		refs, complete := bodyRelations(d.body, d.schema)
		seen[oid] = complete
		for _, r := range refs {
			if may(r.Schema) == may(d.schema) && cat.LookupQualified(r.Schema, r.Name) == nil {
				if h, ok := held[may(r.Name)]; ok {
					r = h
				}
			}
			direct[oid] = append(direct[oid], r)
			unknown[oid] = unknown[oid] || cat.LookupQualified(r.Schema, r.Name) == nil
		}
	}
	for _, oid := range views {
		if !seen[oid] {
			unknown[oid] = true
		}
	}
	maps.DeleteFunc(unknown, func(_ uint32, u bool) bool { return !u })
}

// bodyRelations returns the relations a view's stored body names with
// their database. ok is false when that list may leave one out: the body
// does not lex, or a place where a relation stands holds something this
// function does not know. schema is the view's database.
//
// The server writes every base table and view as `database`.`name`, so a
// bare name is right only where the body defines it as a CTE.
func bodyRelations(body, schema string) (refs []cache.RelName, ok bool) {
	var toks []dialect.Token
	src, prof := []byte(body), Profile{}
	for pos := 0; ; {
		tok, err := prof.NextToken(src, pos)
		if err != nil {
			return nil, false
		}
		if tok.Kind == dialect.KindEOF {
			break
		}
		if pos = tok.End; tok.Kind != dialect.KindWhitespace {
			toks = append(toks, tok)
		}
	}
	text := func(i int) string {
		if i < 0 || i >= len(toks) {
			return ""
		}
		return string(src[toks[i].Start:toks[i].End])
	}
	// word is an unquoted word in capitals, "" for anything else.
	word := func(i int) string {
		if i < 0 || i >= len(toks) || toks[i].Kind != dialect.KindIdent {
			return ""
		}
		return dialect.ASCIIUpper(text(i))
	}
	name := func(i int) (string, bool) {
		if i < 0 || i >= len(toks) || toks[i].Kind != dialect.KindQuotedIdent {
			return "", false
		}
		t := text(i)
		return strings.ReplaceAll(t[1:len(t)-1], "``", "`"), true
	}
	// `c` as (…) and `c` (`x`) as (…)
	may, _ := dialect.RelationFolds(prof)
	ctes := map[string]bool{}
	for i := range toks {
		if n, quoted := name(i); quoted && text(i-1) != "." && (text(i+1) == "(" || word(i+1) == "AS" && text(i+2) == "(") {
			ctes[may(n)] = true
		}
	}

	if t, err := (Frontend{}).Parse(body); err == nil {
		for _, r := range t.DeepTables() {
			switch {
			case r.Schema != "":
				refs = append(refs, cache.RelName{Schema: r.Schema, Name: r.Name})
			case !ctes[may(r.Name)]:
				return refs, false
			}
		}
		return refs, true
	}

	// The bundled parser lacks some of the server's syntax (JSON_TABLE).
	// The tokens are read instead, and every FROM and every JOIN must lead
	// to something known.
	inRefs := map[int]bool{}  // the first tokens of refs
	function := []bool{false} // per open parenthesis: EXTRACT( or TRIM(
	for i := range toks {
		switch {
		case toks[i].Kind == dialect.KindLParen:
			w := word(i - 1)
			function = append(function, w == "EXTRACT" || w == "TRIM")
			continue
		case toks[i].Kind == dialect.KindRParen:
			if len(function) == 1 {
				return refs, false
			}
			function = function[:len(function)-1]
			continue
		case word(i) == "TABLE":
			return refs, false // the statement TABLE t
		case word(i) == "FROM" && !function[len(function)-1]:
		case (word(i) == "JOIN" || word(i) == "STRAIGHT_JOIN") && word(i-1) != "FOR": // USE INDEX FOR JOIN
		default:
			continue
		}
		at := i + 1
		for text(at) == "(" || word(at) == "LATERAL" {
			at++
		}
		switch word(at) {
		case "SELECT", "WITH", "VALUES", "JSON_TABLE", "DUAL":
			continue // what these read stands behind a FROM of its own
		}
		first, quoted := name(at)
		second, qualified := name(at + 2)
		switch {
		case quoted && qualified && text(at+1) == ".":
			refs, inRefs[at] = append(refs, cache.RelName{Schema: first, Name: second}), true
		case quoted && text(at+1) != "." && ctes[may(first)]:
		default:
			return refs, false
		}
	}
	// A name of the view's database anywhere else: `db`.`t`.`c` is a column
	// of a relation found above and `db`.`f`(…) a stored function.
	for i := range toks {
		db, ok1 := name(i)
		rel, ok2 := name(i + 2)
		if !ok1 || !ok2 || text(i+1) != "." || text(i-1) == "." || inRefs[i] || may(db) != may(schema) || text(i+3) == "(" {
			continue
		}
		if !slices.Contains(refs, cache.RelName{Schema: db, Name: rel}) {
			return refs, false
		}
	}
	return refs, true
}

// viewUsage is one VIEW_TABLE_USAGE row; local says the relation is in
// the snapshot's own database.
type viewUsage struct {
	view, schema, name string
	local              bool
}

// viewReadsOf turns the usage rows into SetViewReads' arguments. A
// relation of another database is not in the catalog: if it is a view,
// nothing here says what it reads, so the view naming it is unknown.
func viewReadsOf(views map[string]uint32, usage []viewUsage) (direct map[uint32][]cache.RelName, unknown map[uint32]bool) {
	direct, unknown = map[uint32][]cache.RelName{}, map[uint32]bool{}
	for _, u := range usage {
		oid, ok := views[u.view]
		if !ok {
			continue
		}
		direct[oid] = append(direct[oid], cache.RelName{Schema: u.schema, Name: u.name})
		if !u.local {
			unknown[oid] = true
		}
	}
	return direct, unknown
}

// snapshotAtt narrows an information_schema ordinal_position to the
// catalog's int16 attribute number. MySQL ordinals are 1-based, so a
// well-formed server only ever sends 1..N; a corrupt or hostile server
// returning a value outside 1..32767 used to wrap silently in the
// int16 conversion — silent catalog corruption where an explicit
// refusal is cheap. Refuse, naming the table, column, and bad value.
func snapshotAtt(tbl, col string, ord int64) (int16, error) {
	if ord < 1 || ord > math.MaxInt16 {
		return 0, fmt.Errorf(
			"snapshot: table %q column %q: server returned ordinal_position %d outside 1..%d",
			tbl, col, ord, math.MaxInt16)
	}
	return int16(ord), nil
}

func (o *Oracle) ServerVersion(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	res, err := o.conn.Execute("SELECT VERSION()")
	if err != nil {
		return "", toOracleError(err)
	}
	defer res.Close()
	v, err := res.GetString(0, 0)
	return strings.Clone(v), err // GetString aliases pooled buffers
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

func (o *Oracle) schemaName() (string, error) {
	res, err := o.conn.Execute("SELECT DATABASE()")
	if err != nil {
		return "", toOracleError(err)
	}
	defer res.Close()
	s, err := res.GetString(0, 0)
	return strings.Clone(s), err // GetString aliases pooled buffers
}

// binaryCharset is the MySQL collation id for binary data; string-ish
// columns with this charset are []byte, others are text.
const binaryCharset = 63

func refFromField(f *gomysql.Field) dialect.TypeRef {
	oid := uint32(f.Type)
	if f.Flag&gomysql.UNSIGNED_FLAG != 0 {
		oid |= FlagUnsigned
	}
	switch f.Type {
	case typeVarString, typeString, typeBlob, typeTinyBlob, typeMedumBlob, typeLongBlob:
		if f.Charset == binaryCharset {
			oid |= FlagBinary
		}
	}
	return dialect.TypeRef{OID: oid, Name: typeCodeName(oid)}
}

// typeCodeName renders an encoded type ref for diagnostics.
func typeCodeName(oid uint32) string {
	base := map[uint32]string{
		typeDecimal: "decimal", typeTiny: "tinyint", typeShort: "smallint",
		typeLong: "int", typeFloat: "float", typeDouble: "double",
		typeTimestamp: "timestamp", typeLonglong: "bigint", typeInt24: "mediumint",
		typeDate: "date", typeTime: "time", typeDatetime: "datetime",
		typeYear: "year", typeBit: "bit", typeJSON: "json",
		typeNewDecimal: "decimal", typeEnum: "enum", typeSet: "set",
		typeTinyBlob: "tinytext", typeMedumBlob: "mediumtext",
		typeLongBlob: "longtext", typeBlob: "text",
		typeVarString: "varchar", typeString: "char",
	}
	name, ok := base[oid&^(FlagUnsigned|FlagBinary)]
	if !ok {
		return fmt.Sprintf("mysql type %#x", oid)
	}
	if oid&FlagBinary != 0 {
		switch oid &^ (FlagUnsigned | FlagBinary) {
		case typeVarString:
			name = "varbinary"
		case typeString:
			name = "binary"
		case typeBlob:
			name = "blob"
		case typeTinyBlob:
			name = "tinyblob"
		case typeMedumBlob:
			name = "mediumblob"
		case typeLongBlob:
			name = "longblob"
		}
	}
	if oid&FlagUnsigned != 0 {
		name += " unsigned"
	}
	return name
}

func toOracleError(err error) error {
	if me, ok := errors.AsType[*gomysql.MyError](err); ok {
		return &dialect.OracleError{Pos: -1, SQLState: me.State, Msg: me.Message}
	}
	return &dialect.OracleError{Pos: -1, Msg: err.Error()}
}
