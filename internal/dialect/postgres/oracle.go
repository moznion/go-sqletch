package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// Oracle is the server-backed PostgreSQL type oracle: it lets the
// database itself be the type checker via the extended protocol's
// Parse/Describe. See docs/design/04-type-oracle.md.
type Oracle struct {
	conn *pgx.Conn
	seq  atomic.Uint64
}

var _ dialect.Oracle = (*Oracle)(nil)

func NewOracle(conn *pgx.Conn) *Oracle { return &Oracle{conn: conn} }

func (o *Oracle) Describe(ctx context.Context, sql string) (dialect.Desc, error) {
	name := fmt.Sprintf("sqletch_describe_%d", o.seq.Add(1))
	sd, err := o.conn.Prepare(ctx, name, sql)
	if err != nil {
		return dialect.Desc{}, mapOracleErr(err)
	}
	defer func() { _ = o.conn.Deallocate(ctx, name) }()

	desc := dialect.Desc{}
	var oids []uint32
	oids = append(oids, sd.ParamOIDs...)
	for _, f := range sd.Fields {
		oids = append(oids, f.DataTypeOID)
	}
	types, err := o.typeRefs(ctx, oids)
	if err != nil {
		return dialect.Desc{}, err
	}
	for _, oid := range sd.ParamOIDs {
		desc.Params = append(desc.Params, types[oid].ref(oid))
	}
	for _, f := range sd.Fields {
		desc.Columns = append(desc.Columns, dialect.ColumnDesc{
			Name:   string(f.Name),
			Type:   types[f.DataTypeOID].ref(f.DataTypeOID),
			SrcRel: f.TableOID,
			SrcAtt: int16(f.TableAttributeNumber),
		})
	}
	return desc, nil
}

// genericPlanPrefix wraps a rendering for GENERIC_PLAN. Error positions
// PostgreSQL reports are relative to this whole string, so plan-stage
// diagnostics subtract its length to become rendering-relative (see
// dialect.ShiftOracleErrPos).
const genericPlanPrefix = "EXPLAIN (GENERIC_PLAN) "

// Plan surfaces planner-stage errors invisible to prepare. GENERIC_PLAN
// (PostgreSQL 16+) plans a parameterized statement without values —
// exactly the shape-verification need. The caller has described sql
// before: this is a simple query too (see PlanText), and it is the
// Prepare of Describe that refuses a second statement.
func (o *Oracle) Plan(ctx context.Context, sql string) error {
	if _, err := o.conn.Exec(ctx, genericPlanPrefix+sql); err != nil {
		return dialect.ShiftOracleErrPos(mapOracleErr(err), len(genericPlanPrefix))
	}
	return nil
}

// PlanText returns the planner's textual output for a shape — the
// `explain --analyze` payload. It goes through pgconn's raw simple
// query: GENERIC_PLAN takes bare $n placeholders without values, and
// pgx's higher-level paths would demand arguments for them.
//
// A simple query runs every statement of its text and the EXPLAIN in
// front covers the first one only, so the rendering is prepared first:
// the server refuses to prepare more than one statement.
func (o *Oracle) PlanText(ctx context.Context, sql string) (string, error) {
	if _, err := o.conn.PgConn().Prepare(ctx, "", sql, nil); err != nil {
		return "", mapOracleErr(err)
	}
	results, err := o.conn.PgConn().Exec(ctx, genericPlanPrefix+sql).ReadAll()
	if err != nil {
		return "", dialect.ShiftOracleErrPos(mapOracleErr(err), len(genericPlanPrefix))
	}
	var b strings.Builder
	for _, res := range results {
		if res.Err != nil {
			return "", dialect.ShiftOracleErrPos(mapOracleErr(res.Err), len(genericPlanPrefix))
		}
		for _, row := range res.Rows {
			if len(row) > 0 {
				b.Write(row[0])
				b.WriteByte('\n')
			}
		}
	}
	return b.String(), nil
}

// snapshotQuery reads the tables and their columns. A column counts as NOT
// NULL only when no row can hold a NULL in it: PostgreSQL 18 sets attnotnull
// for a not-null constraint added NOT VALID too, which leaves the NULLs of
// the rows that were there, so a column with such a constraint is nullable
// until the constraint is validated. PostgreSQL 16 and 17 keep no not-null
// constraint in pg_constraint (contype 'n'), and there attnotnull decides
// alone. A relation without columns (CREATE VIEW v AS SELECT FROM t) is one
// row whose column fields are NULL: a query can count its rows.
const snapshotQuery = `
SELECT n.nspname, c.relname, c.oid,
       (c.relhassubclass AND c.relkind = 'r') AS has_children,
       (c.relkind IN ('v', 'm')) AS is_view,
       a.attname, a.attnum, a.atttypid, t.typname,
       (a.attnotnull AND NOT EXISTS (
           SELECT 1 FROM pg_constraint k
           WHERE k.conrelid = c.oid AND k.contype = 'n'
             AND NOT k.convalidated AND a.attnum = ANY (k.conkey)
       )) AS not_null,
       a.atthasdef
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
LEFT JOIN pg_type t ON t.oid = a.atttypid
WHERE c.relkind IN ('r', 'v', 'm', 'p')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
ORDER BY n.nspname, c.relname, a.attnum`

func (o *Oracle) Snapshot(ctx context.Context) (*cache.Catalog, error) {
	rows, err := o.conn.Query(ctx, snapshotQuery)
	if err != nil {
		return nil, mapOracleErr(err)
	}
	defer rows.Close()

	cat := &cache.Catalog{}
	var cur *cache.Table
	for rows.Next() {
		var schema, rel string
		var oid uint32
		var hasChildren, isView bool
		var col, typ *string
		var typOID *uint32
		var att *int16
		var notNull, hasDef *bool
		if err := rows.Scan(&schema, &rel, &oid, &hasChildren, &isView, &col, &att, &typOID, &typ, &notNull, &hasDef); err != nil {
			return nil, err
		}
		if cur == nil || cur.OID != oid {
			cat.Tables = append(cat.Tables, cache.Table{
				Schema: schema, Name: rel, OID: oid, HasChildren: hasChildren, IsView: isView,
				Cols: []cache.Column{},
			})
			cur = &cat.Tables[len(cat.Tables)-1]
		}
		if col == nil {
			continue
		}
		cur.Cols = append(cur.Cols, cache.Column{
			Name: *col, Att: *att, TypeOID: *typOID, TypeName: *typ,
			NotNull: *notNull, HasDefault: *hasDef,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := o.viewReads(ctx, cat); err != nil {
		return nil, err
	}
	if err := o.inherits(ctx, cat); err != nil {
		return nil, err
	}
	if err := o.shadowedBuiltins(ctx, cat); err != nil {
		return nil, err
	}
	if err := o.foreignTables(ctx, cat); err != nil {
		return nil, err
	}
	// Everything above read the facts of the current nullability record.
	cat.Nullability = cache.NullabilityVersion
	return cat, nil
}

// foreignTablesQuery lists the foreign tables of the schemas the
// snapshot reads. The snapshot keeps no table for them (snapshotQuery):
// PostgreSQL checks none of their constraints.
const foreignTablesQuery = `
SELECT n.nspname, c.relname
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'f'
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
ORDER BY 1, 2`

// foreignTables records the foreign tables' names
// (cache.Catalog.ForeignTables).
func (o *Oracle) foreignTables(ctx context.Context, cat *cache.Catalog) error {
	rows, err := o.conn.Query(ctx, foreignTablesQuery)
	if err != nil {
		return mapOracleErr(err)
	}
	defer rows.Close()
	var names []cache.RelName
	for rows.Next() {
		var n cache.RelName
		if err := rows.Scan(&n.Schema, &n.Name); err != nil {
			return err
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	cat.SetForeignTables(names)
	return nil
}

// shadowedBuiltinsQuery lists the names in $1 that a function not
// created by initdb carries, whatever its kind (function, aggregate,
// window function, procedure), arguments or schema: an unqualified call
// resolves through the session's search_path, which the snapshot cannot
// know, to the best argument match. The function's own oid decides
// (FirstNormalObjectId, 16384), never its schema: a superuser can create
// a function in pg_catalog.
const shadowedBuiltinsQuery = `
SELECT DISTINCT p.proname::text
FROM pg_proc p
WHERE p.oid >= 16384
  AND p.proname::text = ANY($1::text[])
ORDER BY 1`

// shadowedBuiltins records which builtin names of the nullability
// analyzer a user-defined function carries (cache.Catalog.ShadowedBuiltins).
func (o *Oracle) shadowedBuiltins(ctx context.Context, cat *cache.Catalog) error {
	rows, err := o.conn.Query(ctx, shadowedBuiltinsQuery, dialect.NullabilityBuiltins())
	if err != nil {
		return mapOracleErr(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	cat.SetShadowedBuiltins(names)
	return nil
}

// inheritsQuery lists every inheritance child and every partition with
// its direct parents. Every kind of table is kept: a foreign table can
// be a child or a partition, and its rows are returned by a read of its
// parents like any other child's. pg_inherits also links a partition's
// index to the partitioned index; an index returns no rows, so those
// edges are left out.
const inheritsQuery = `
SELECT cn.nspname, c.relname, pn.nspname, p.relname
FROM pg_inherits i
JOIN pg_class c ON c.oid = i.inhrelid
JOIN pg_namespace cn ON cn.oid = c.relnamespace
JOIN pg_class p ON p.oid = i.inhparent
JOIN pg_namespace pn ON pn.oid = p.relnamespace
WHERE c.relkind IN ('r', 'p', 'f') AND p.relkind IN ('r', 'p', 'f')
ORDER BY 1, 2, 3, 4`

// inherits records which relations inherit from which
// (cache.Catalog.Inherits).
func (o *Oracle) inherits(ctx context.Context, cat *cache.Catalog) error {
	rows, err := o.conn.Query(ctx, inheritsQuery)
	if err != nil {
		return mapOracleErr(err)
	}
	defer rows.Close()
	direct := map[cache.RelName][]cache.RelName{}
	for rows.Next() {
		var child, parent cache.RelName
		if err := rows.Scan(&child.Schema, &child.Name, &parent.Schema, &parent.Name); err != nil {
			return err
		}
		direct[child] = append(direct[child], parent)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	cat.SetInherits(direct)
	return nil
}

// viewReadsQuery lists, per view (and materialized view), the relations
// its rewrite rule depends on: what the view's body reads, sublinks and
// CTE bodies included. A view always depends on itself through its own
// columns; that row is left out.
const viewReadsQuery = `
SELECT DISTINCT r.ev_class::oid, n.nspname, c.relname
FROM pg_rewrite r
JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid
                AND d.refclassid = 'pg_class'::regclass
JOIN pg_class c ON c.oid = d.refobjid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE d.refobjid <> r.ev_class
ORDER BY 1, 2, 3`

// viewReads records what each view of cat reads (cache.Table.Reads).
// What a function called by a view reads is not a dependency of the
// view and stays invisible.
func (o *Oracle) viewReads(ctx context.Context, cat *cache.Catalog) error {
	rows, err := o.conn.Query(ctx, viewReadsQuery)
	if err != nil {
		return mapOracleErr(err)
	}
	defer rows.Close()
	direct := map[uint32][]cache.RelName{}
	for rows.Next() {
		var view uint32
		var schema, rel string
		if err := rows.Scan(&view, &schema, &rel); err != nil {
			return err
		}
		direct[view] = append(direct[view], cache.RelName{Schema: schema, Name: rel})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	cat.SetViewReads(direct, nil)
	return nil
}

func (o *Oracle) ServerVersion(ctx context.Context) (string, error) {
	var v string
	if err := o.conn.QueryRow(ctx, "SHOW server_version").Scan(&v); err != nil {
		return "", err
	}
	return v, nil
}

// firstNormalObjectID is PostgreSQL's FirstNormalObjectId: every OID
// below it is assigned at initdb (built-in), every OID at or above it to
// a user-defined object — extension types included.
const firstNormalObjectID = 16384

// typeRefsQuery resolves the oracle's type OIDs to names and, for
// user-defined types, their kind and enum labels (design 26 §4.1).
const typeRefsQuery = `
SELECT t.oid, t.typname, n.nspname, t.typtype::text,
       array(SELECT e.enumlabel::text FROM pg_enum e
             WHERE e.enumtypid = t.oid ORDER BY e.enumsortorder)
FROM pg_type t
JOIN pg_namespace n ON n.oid = t.typnamespace
WHERE t.oid = ANY($1)`

// StaleEntry reports whether a committed oracle entry predates design
// 26: it names a user-defined type but records no kind. Describe records
// a kind for EVERY user-defined OID, so that combination cannot come
// from a current run; reading the entry anyway would make an enum look
// unmapped (SQLETCH311) instead of being re-described (D4). The caller
// treats a stale entry as a miss.
func StaleEntry(e *cache.OracleEntry) bool {
	for _, p := range e.Params {
		if p.OID >= firstNormalObjectID && p.Kind == "" {
			return true
		}
	}
	for _, c := range e.Columns {
		if c.OID >= firstNormalObjectID && c.TypeKind == "" {
			return true
		}
	}
	return false
}

type typeInfo struct {
	name, schema, kind string
	labels             []string
}

// ref builds the TypeRef for oid. Ext is attached for EVERY user-defined
// type and never for a built-in, keyed on the OID range rather than on
// TypeMap membership, so what a cold Describe records does not depend
// on the static Go mapping table (design 26 §4.1, D4).
func (ti typeInfo) ref(oid uint32) dialect.TypeRef {
	tr := dialect.TypeRef{OID: oid, Name: ti.name}
	if oid >= firstNormalObjectID && ti.kind != "" {
		tr.Ext = &dialect.TypeExt{Schema: ti.schema, Kind: ti.kind}
		if ti.kind == dialect.TypeKindEnum {
			tr.Ext.Labels = ti.labels
		}
	}
	return tr
}

func (o *Oracle) typeRefs(ctx context.Context, oids []uint32) (map[uint32]typeInfo, error) {
	out := map[uint32]typeInfo{}
	if len(oids) == 0 {
		return out, nil
	}
	rows, err := o.conn.Query(ctx, typeRefsQuery, oids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var oid uint32
		var ti typeInfo
		if err := rows.Scan(&oid, &ti.name, &ti.schema, &ti.kind, &ti.labels); err != nil {
			return nil, err
		}
		out[oid] = ti
	}
	return out, rows.Err()
}

func mapOracleErr(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	pos := -1
	if pgErr.Position > 0 {
		// Position is 1-based; PostgreSQL counts characters, which for
		// sqletch renderings (predominantly ASCII SQL) coincides with
		// bytes closely enough for diagnostics — a multibyte rendering
		// can still drift the span by the number of multibyte runes left
		// of the error (right span, right verdict). Plan-stage callers
		// wrap the rendering in an all-ASCII EXPLAIN prefix and strip its
		// length via dialect.ShiftOracleErrPos, so the prefix never
		// contributes drift.
		pos = int(pgErr.Position) - 1
	}
	return &dialect.OracleError{
		Pos:      pos,
		SQLState: pgErr.Code,
		Msg:      pgErr.Message,
		// 42P18 = indeterminate_datatype ("could not determine data
		// type of parameter"); 42725 = ambiguous_function/operator
		// (e.g. unknown + unknown). Both share the same remedy: an
		// explicit cast on the parameter (SQLETCH201's hint).
		Indeterminate: pgErr.Code == "42P18" || pgErr.Code == "42725",
	}
}
