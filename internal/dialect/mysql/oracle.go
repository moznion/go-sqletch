package mysql

import (
	"context"
	"errors"
	"fmt"
	"math"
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
       (t.table_type = 'VIEW') AS is_view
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
		if err := errors.Join(err1, err2, err3, err4, err5, err6, err7); err != nil {
			return nil, fmt.Errorf("snapshot row %d: %w", i, err)
		}
		// go-mysql's GetString is zero-copy over pooled row buffers;
		// anything retained past res.Close() must own its bytes, or a
		// later query on the connection rewrites the catalog in place.
		tbl, col, typ = strings.Clone(tbl), strings.Clone(col), strings.Clone(typ)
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
			NotNull: notNull != 0, HasDefault: hasDef != 0,
		})
	}
	if err := o.viewReads(cat); err != nil {
		return nil, err
	}
	if err := o.mergeMembers(cat, schema); err != nil {
		return nil, err
	}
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
// SHOW CREATE TABLE prints the list. A catalog without MERGE tables is
// left untouched.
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
		members, err := mergeUnion(ddl, schema)
		if err != nil {
			return fmt.Errorf("read the members of MERGE table %q: %w", name, err)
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

func (o *Oracle) showCreateTable(name string) (string, error) {
	res, err := o.conn.Execute("SHOW CREATE TABLE `" + strings.ReplaceAll(name, "`", "``") + "`")
	if err != nil {
		return "", err
	}
	defer res.Close()
	ddl, err := res.GetString(0, 1)
	return strings.Clone(ddl), err
}

// mergeUnion returns the tables of the UNION option in a MERGE table's
// SHOW CREATE TABLE text. The table options follow the parenthesis that
// closes the column list; the text is read by tokens, because a name can
// hold a line break or a parenthesis. An unqualified member belongs to
// schema. A text without a closed column list, and anything else after
// UNION than the printed form, is an error: a member that is not recorded
// would be read unscoped.
func mergeUnion(ddl, schema string) ([]cache.RelName, error) {
	src, prof := []byte(ddl), Profile{}
	var toks []string // of the table options
	union := -1
	depth, options := 0, false
	for pos := 0; ; {
		if !options && strings.HasPrefix(ddl[pos:], "/*!") {
			// The lexer refuses executable comments. In the column list the
			// server prints only attributes in them (`/*!80000 INVISIBLE */`).
			n := strings.Index(ddl[pos:], "*/")
			if n < 0 {
				return nil, fmt.Errorf("unterminated comment in %q", ddl)
			}
			pos += n + len("*/")
			continue
		}
		tok, err := prof.NextToken(src, pos)
		if err != nil {
			return nil, fmt.Errorf("SHOW CREATE TABLE text %q: %w", ddl, err)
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
			case dialect.KindRParen:
				depth--
				options = depth == 0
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
		return nil, fmt.Errorf("no closed column list in %q", ddl)
	}
	if union < 0 {
		return nil, nil // no member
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
		return nil, bad
	}
	var out []cache.RelName
	for {
		name, ok := strings.CutPrefix(next(), "`")
		if !ok {
			return nil, bad
		}
		m := cache.RelName{Schema: schema, Name: name}
		sep := next()
		if sep == "." {
			if m.Name, ok = strings.CutPrefix(next(), "`"); !ok {
				return nil, bad
			}
			m.Schema, sep = name, next()
		}
		out = append(out, m)
		switch sep {
		case ",":
		case ")":
			return out, nil
		default:
			return nil, bad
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

// viewReads records what each view of cat reads (cache.Table.Reads).
// A catalog without views asks the server nothing.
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
	cat.SetViewReads(viewReadsOf(views, usage))
	return nil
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
