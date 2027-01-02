package policy

import (
	"cmp"
	"fmt"
	"math/bits"
	"slices"
	"strings"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// The relation model (testing.md §7.5): a small schema of tables, views
// and policies, written as DIRECT edges, plus one query. It is the input
// of an expectation that shares no code with the catalog closures
// (cache.SetInherits, InheritedFrom, SetViewReads) or with the rule that
// reads them (viewReadFor). Where the model and the implementation
// disagree, one of them is wrong about which relations return the same
// rows.

type relKind uint8

const (
	relPlain       relKind = iota // an ordinary table; may inherit from ordinary tables
	relPartitioned                // PARTITION BY; holds no row of its own; may be a partition itself
	relPartition                  // a leaf partition of a partitioned table
	relMerge                      // MySQL: ENGINE=MERGE; holds no row of its own, returns its members'
)

// modelRel is a table or a view. Indexes are positions in relModel.rels:
// tables first, then views, and every edge points to an earlier index, so
// each prefix of a model is a model and the graph has no cycle.
type modelRel struct {
	schema, name string
	view         bool
	kind         relKind
	parents      []int // table: the tables it inherits from, its partitioned parent, or the MERGE tables that list it
	reads        []int // view: the relations its body names
	unknown      bool  // view: nothing says what the body reads
	swapped      bool  // table, MySQL: declares tenant_id before id
}

type modelPolicy struct {
	name       string
	designated []int // relation indexes; the policy lists their names
	kinds      []dialect.StmtKind
}

// catalogAge is the release that wrote the committed catalog.
type catalogAge uint8

const (
	ageCurrent       catalogAge = iota
	ageNoInheritance            // written before the current relations record
	ageNoViewReads              // written before the view-reads record
)

// The query forms. r and s are relations of the model (or the ghost, a
// name the catalog does not hold).
const (
	formSelect = iota
	formJoin
	formExists
	formUpdate
	formDelete
	formInsert
	formDeleteUsing
	formInsertSelect
	formUpdateFrom
	formDeleteCTE
	formUpsert
	numForms
)

type relModel struct {
	mysql  bool // the schema, the query and the snapshot are MySQL's, not PostgreSQL's
	rels   []modelRel
	pols   []modelPolicy
	form   int
	r, s   int // len(rels) = the ghost
	optOut int // 0 none; i = policy i-1; len(pols)+1 = a policy that does not exist
	age    catalogAge
	perm   uint8
}

const (
	maxModelTables = 6
	maxModelViews  = 4
	maxModelPols   = 3
	maxModelEdges  = 3 // per relation
	ghostName      = "ghost_rel"
)

type byteReader struct {
	data []byte
	pos  int
}

func (b *byteReader) next() int {
	if b.pos >= len(b.data) {
		return 0
	}
	b.pos++
	return int(b.data[b.pos-1])
}

// lowestBits returns up to limit set positions of mask for which ok
// holds, lowest first.
func lowestBits(mask, n, limit int, ok func(int) bool) []int {
	var out []int
	for i := 0; i < n && len(out) < limit; i++ {
		if mask&(1<<i) != 0 && ok(i) {
			out = append(out, i)
		}
	}
	return out
}

// decodeRelModel reads a model from fuzz bytes. Every byte string is a
// model: values are reduced into range, an edge that PostgreSQL would
// refuse is dropped, and input that ends early reads as zeros.
func decodeRelModel(data []byte) relModel {
	b := &byteReader{data: data}
	var m relModel
	nt := 1 + b.next()%maxModelTables
	for i := range nt {
		kind, mask, nameByte := relKind(b.next()%3), b.next(), b.next()
		rel := modelRel{kind: kind}
		switch kind {
		case relPlain:
			// An ordinary table inherits only from ordinary tables.
			rel.parents = lowestBits(mask, i, maxModelEdges, func(j int) bool { return m.rels[j].kind == relPlain })
		case relPartitioned, relPartition:
			// A partition has exactly one parent, a partitioned table.
			rel.parents = lowestBits(mask, i, 1, func(j int) bool { return m.rels[j].kind == relPartitioned })
			if kind == relPartition && len(rel.parents) == 0 {
				rel.kind = relPlain
			}
		}
		rel.schema, rel.name = modelName(m.rels, i, "t", nameByte)
		rel.swapped = nameByte%16 >= 12
		m.rels = append(m.rels, rel)
	}
	nv := b.next() % (maxModelViews + 1)
	for i := nt; i < nt+nv; i++ {
		flags, mask, nameByte := b.next(), b.next()|b.next()<<8, b.next()
		rel := modelRel{view: true, unknown: flags&1 != 0}
		rel.reads = lowestBits(mask, i, maxModelEdges, func(int) bool { return true })
		rel.schema, rel.name = modelName(m.rels, i, "v", nameByte)
		m.rels = append(m.rels, rel)
	}
	n := len(m.rels)
	np := 1 + b.next()%maxModelPols
	for i := range np {
		mask, kinds := b.next()|b.next()<<8, b.next()%8
		p := modelPolicy{name: fmt.Sprintf("pol%d", i)}
		// A policy lists bare lowercase names (design 14 §11.3).
		p.designated = lowestBits(mask, n, n, func(j int) bool { return m.rels[j].name == strings.ToLower(m.rels[j].name) })
		for bit, k := range []dialect.StmtKind{dialect.StmtSelect, dialect.StmtUpdate, dialect.StmtDelete} {
			if kinds&(1<<bit) != 0 {
				p.kinds = append(p.kinds, k)
			}
		}
		m.pols = append(m.pols, p)
	}
	m.form = b.next() % numForms
	m.r, m.s = b.next()%(n+1), b.next()%(n+1)
	m.optOut = b.next() % (np + 2)
	switch b.next() % 8 {
	case 6:
		m.age = ageNoInheritance
	case 7:
		m.age = ageNoViewReads
	}
	m.perm = uint8(b.next())
	if b.next()%4 == 1 {
		m.toMySQL()
	} else {
		for i := range m.rels {
			m.rels[i].swapped = false // PostgreSQL maps a child's columns by name
		}
	}
	return m
}

// toMySQL turns a decoded PostgreSQL model into a MySQL one. There,
// tables share rows through MERGE tables only: a table that had children
// and no parent lists them as its members, a partitioned table is a MERGE
// table (without members, since its partitions keep no edge), and every
// other table is an ordinary one that keeps its edges to MERGE tables. A
// MERGE table cannot be a member. One database has one schema, and no
// statement of MySQL modifies data in a CTE.
func (m *relModel) toMySQL() {
	m.mysql = true
	merge := make([]bool, len(m.rels))
	for i, r := range m.rels {
		merge[i] = r.kind == relPartitioned
		for _, p := range r.parents {
			if len(m.rels[p].parents) == 0 {
				merge[p] = true
			}
		}
	}
	for i := range m.rels {
		r := &m.rels[i]
		if r.schema == "alt" {
			prefix := "t"
			if r.view {
				prefix = "v"
			}
			r.schema, r.name = "public", prefix+fmt.Sprint(i)
		}
		if r.view {
			continue
		}
		r.kind = relPlain
		var parents []int
		if merge[i] {
			r.kind = relMerge
		} else {
			for _, p := range r.parents {
				if merge[p] {
					parents = append(parents, p)
				}
			}
		}
		r.parents = parents
	}
	if m.form == formDeleteCTE {
		m.form = formSelect
	}
}

func (m relModel) profile() dialect.LexerProfile {
	if m.mysql {
		return mysql.Profile{}
	}
	return postgres.Profile{}
}

func (m relModel) frontend() dialect.Frontend {
	if m.mysql {
		return mysql.Frontend{}
	}
	return postgres.Frontend{}
}

// modelName names relation i: its own name, the same name in capitals
// (a quoted identifier, which no policy can list), or the previous
// relation's name in a second schema.
func modelName(earlier []modelRel, i int, prefix string, nameByte int) (schema, name string) {
	switch nameByte % 4 {
	case 2:
		return "public", strings.ToUpper(prefix) + fmt.Sprint(i)
	case 3:
		if i > 0 && earlier[i-1].schema == "public" {
			return "alt", earlier[i-1].name
		}
	}
	return "public", prefix + fmt.Sprint(i)
}

// encodeRelModel is decodeRelModel's inverse for a model the decoder can
// produce: the fixed cases are written as models and stored as seeds.
func encodeRelModel(m relModel) []byte {
	var out []byte
	nameByte := func(i int) byte {
		switch r := m.rels[i]; {
		case r.schema == "alt":
			return 3
		case r.name != strings.ToLower(r.name):
			return 2
		}
		return 0
	}
	mask := func(idx []int) int {
		v := 0
		for _, i := range idx {
			v |= 1 << i
		}
		return v
	}
	nt := 0
	for _, r := range m.rels {
		if !r.view {
			nt++
		}
	}
	out = append(out, byte(nt-1))
	for i := range nt {
		kind := m.rels[i].kind
		if kind == relMerge { // toMySQL's two sources of a MERGE table
			kind = relPartitioned
			if slices.ContainsFunc(m.rels, func(r modelRel) bool { return slices.Contains(r.parents, i) }) {
				kind = relPlain
			}
		}
		name := nameByte(i)
		if m.rels[i].swapped {
			name |= 12
		}
		out = append(out, byte(kind), byte(mask(m.rels[i].parents)), name)
	}
	out = append(out, byte(len(m.rels)-nt))
	for i := nt; i < len(m.rels); i++ {
		flags := byte(0)
		if m.rels[i].unknown {
			flags = 1
		}
		v := mask(m.rels[i].reads)
		out = append(out, flags, byte(v), byte(v>>8), nameByte(i))
	}
	out = append(out, byte(len(m.pols)-1))
	for _, p := range m.pols {
		kinds := byte(0)
		for _, k := range p.kinds {
			switch k {
			case dialect.StmtSelect:
				kinds |= 1
			case dialect.StmtUpdate:
				kinds |= 2
			case dialect.StmtDelete:
				kinds |= 4
			}
		}
		v := mask(p.designated)
		out = append(out, byte(v), byte(v>>8), kinds)
	}
	age := byte(0)
	switch m.age {
	case ageNoInheritance:
		age = 6
	case ageNoViewReads:
		age = 7
	}
	engine := byte(0)
	if m.mysql {
		engine = 1
	}
	return append(out, byte(m.form), byte(m.r), byte(m.s), byte(m.optOut), age, m.perm, engine)
}

// columns are the columns of relation i in their order.
func (m relModel) columns(i int) []string {
	if m.rels[i].swapped {
		return []string{"tenant_id", "id"}
	}
	return []string{"id", "tenant_id"}
}

// mixesColumns reports that a MERGE table gives the columns of a member
// each other's names: MySQL maps them by position.
func (m relModel) mixesColumns(i int) bool {
	return m.rels[i].kind == relMerge && slices.ContainsFunc(m.rels, func(r modelRel) bool {
		return slices.Contains(r.parents, i) && r.swapped != m.rels[i].swapped
	})
}

func (m relModel) relName(i int) cache.RelName {
	if i == len(m.rels) {
		return cache.RelName{Schema: "public", Name: ghostName}
	}
	return cache.RelName{Schema: m.rels[i].schema, Name: m.rels[i].name}
}

func relNameLess(a, b cache.RelName) int {
	return cmp.Or(strings.Compare(a.Schema, b.Schema), strings.Compare(a.Name, b.Name))
}

// ---- the independent expectation ----

// rowSources gives, per table, the set of tables whose rows a read of it
// returns: every table starts with a row of its own, and a row is handed
// to each direct parent (a MERGE table is one of its members) until
// nothing changes. No ancestor or descendant list is computed anywhere.
func (m relModel) rowSources() []uint16 {
	src := make([]uint16, len(m.rels))
	for i, r := range m.rels {
		if !r.view {
			src[i] = 1 << i
		}
	}
	for changed := true; changed; {
		changed = false
		for i, r := range m.rels {
			for _, p := range r.parents {
				if src[p]|src[i] != src[p] {
					src[p] |= src[i]
					changed = true
				}
			}
		}
	}
	return src
}

// usedBy lists what the engine reports view i to use: the relations its
// body names, and on MySQL also the members of a MERGE table among them.
func (m relModel) usedBy(i int) []int {
	out := slices.Clone(m.rels[i].reads)
	if !m.mysql {
		return out
	}
	for _, d := range m.rels[i].reads {
		for j, r := range m.rels {
			if slices.Contains(r.parents, d) && !slices.Contains(out, j) {
				out = append(out, j)
			}
		}
	}
	return out
}

// viewDeps gives, per view, every relation its rows can come through
// (the relations it names, and what the views among them name), and
// whether any of them is unknown. Same method: hand over until nothing
// changes.
func (m relModel) viewDeps() (deps []uint16, unknown []bool) {
	deps, unknown = make([]uint16, len(m.rels)), make([]bool, len(m.rels))
	for i, r := range m.rels {
		unknown[i] = r.view && r.unknown
	}
	for changed := true; changed; {
		changed = false
		for i := range m.rels {
			for _, d := range m.usedBy(i) {
				want := deps[i] | 1<<d | deps[d]
				if want != deps[i] || (unknown[d] && !unknown[i]) {
					deps[i], unknown[i] = want, unknown[i] || unknown[d]
					changed = true
				}
			}
		}
	}
	return deps, unknown
}

func (m relModel) covers(p modelPolicy, k dialect.StmtKind) bool {
	if len(p.kinds) == 0 {
		return k == dialect.StmtSelect || k == dialect.StmtUpdate || k == dialect.StmtDelete
	}
	return slices.Contains(p.kinds, k)
}

// designatedName: a policy designates by the name a query writes, in
// every schema.
func (m relModel) designatedName(p modelPolicy, name string) bool {
	for _, i := range p.designated {
		if m.rels[i].name == name {
			return true
		}
	}
	return false
}

// A use is one place the query names a relation.
type relRole uint8

const (
	roleRead         relRole = iota // a read; the statement's kind decides who governs it
	roleWrite                       // the UPDATE or DELETE target
	roleInsert                      // a plain INSERT target: no existing row is touched
	roleUpsert                      // an INSERT target whose conflict arm rewrites a row
	roleNestedDelete                // the target of a DELETE in a CTE (its RETURNING is read)
	roleCTE                         // a name the statement defines (a WITH entry, an alias in a DELETE list), which the catalog does not hold
)

type relUse struct {
	rel  int
	role relRole
}

// query returns the statement and the uses it makes of r and s.
func (m relModel) query() (sql string, kind dialect.StmtKind, uses []relUse) {
	if m.mysql {
		return m.mysqlQuery()
	}
	ref := func(i int) string {
		n := m.relName(i)
		name := n.Name
		if name != strings.ToLower(name) {
			name = `"` + name + `"`
		}
		return n.Schema + "." + name
	}
	r, s := ref(m.r), ref(m.s)
	switch m.form {
	case formSelect:
		return "SELECT r.id FROM " + r + " AS r", dialect.StmtSelect, []relUse{{m.r, roleRead}}
	case formJoin:
		return "SELECT s.id FROM " + s + " AS s JOIN " + r + " AS r ON r.id = s.id", dialect.StmtSelect,
			[]relUse{{m.s, roleRead}, {m.r, roleRead}}
	case formExists:
		return "SELECT s.id FROM " + s + " AS s WHERE EXISTS (SELECT 1 FROM " + r + " AS r WHERE r.id = s.id)", dialect.StmtSelect,
			[]relUse{{m.s, roleRead}, {m.r, roleRead}}
	case formUpdate:
		return "UPDATE " + r + " AS r SET tenant_id = r.tenant_id", dialect.StmtUpdate, []relUse{{m.r, roleWrite}}
	case formDelete:
		return "DELETE FROM " + r + " AS r", dialect.StmtDelete, []relUse{{m.r, roleWrite}}
	case formInsert:
		return "INSERT INTO " + r + " AS r (id, tenant_id) VALUES (1, 1)", dialect.StmtInsert, []relUse{{m.r, roleInsert}}
	case formDeleteUsing:
		return "DELETE FROM " + s + " AS s USING " + r + " AS r WHERE r.id = s.id", dialect.StmtDelete,
			[]relUse{{m.s, roleWrite}, {m.r, roleRead}}
	case formInsertSelect:
		return "INSERT INTO " + s + " AS s (id, tenant_id) SELECT r.id, r.tenant_id FROM " + r + " AS r", dialect.StmtInsert,
			[]relUse{{m.s, roleInsert}, {m.r, roleRead}}
	case formUpdateFrom:
		return "UPDATE " + s + " AS s SET tenant_id = r.tenant_id FROM " + r + " AS r WHERE r.id = s.id", dialect.StmtUpdate,
			[]relUse{{m.s, roleWrite}, {m.r, roleRead}}
	case formDeleteCTE:
		return "WITH d AS (DELETE FROM " + r + " AS r RETURNING r.id) SELECT d.id FROM d", dialect.StmtSelect,
			[]relUse{{m.r, roleNestedDelete}, {len(m.rels), roleCTE}}
	default: // formUpsert
		return "INSERT INTO " + r + " AS r (id, tenant_id) VALUES (1, 1) ON CONFLICT (id) DO UPDATE SET tenant_id = 2", dialect.StmtInsert,
			[]relUse{{m.r, roleUpsert}}
	}
}

// mysqlQuery is query in MySQL's grammar. The uses are the same, and one
// more where the statement names its target by an alias.
func (m relModel) mysqlQuery() (sql string, kind dialect.StmtKind, uses []relUse) {
	pg := m
	pg.mysql = false
	sql, kind, uses = pg.query()
	r, s := m.relName(m.r).Name, m.relName(m.s).Name
	switch m.form {
	case formInsert:
		sql = "INSERT INTO " + r + " (id, tenant_id) VALUES (1, 1)"
	case formDeleteUsing:
		sql = "DELETE s FROM " + s + " AS s JOIN " + r + " AS r ON r.id = s.id"
		// The frontend reports the target list's name too. It is an alias
		// that the statement defines: the same case as a WITH entry.
		uses = append(uses, relUse{len(m.rels), roleCTE})
	case formInsertSelect:
		sql = "INSERT INTO " + s + " (id, tenant_id) SELECT r.id, r.tenant_id FROM " + r + " AS r"
	case formUpdateFrom:
		sql = "UPDATE " + s + " AS s JOIN " + r + " AS r ON r.id = s.id SET s.tenant_id = r.tenant_id"
	case formUpsert:
		sql = "INSERT INTO " + r + " (id, tenant_id) VALUES (1, 1) ON DUPLICATE KEY UPDATE tenant_id = 2"
	default:
		sql = strings.NewReplacer("public.", "", `"`, "").Replace(sql)
	}
	return sql, kind, uses
}

// governs: does policy p answer for this use (design 14 §D6)? A read
// inside a statement that writes decides which rows are written, so the
// statement's kind or select is enough; a write answers to its own kind;
// a plain INSERT touches no existing row.
func (m relModel) governs(p modelPolicy, kind dialect.StmtKind, u relUse) bool {
	switch u.role {
	case roleRead, roleCTE:
		return m.covers(p, dialect.StmtSelect) || (kind != dialect.StmtSelect && m.covers(p, kind))
	case roleWrite:
		return m.covers(p, kind)
	case roleUpsert:
		return m.covers(p, dialect.StmtUpdate)
	case roleNestedDelete:
		return m.covers(p, dialect.StmtDelete) || m.covers(p, dialect.StmtSelect)
	}
	return false
}

// verdict is what the specification asks for one policy on the model's
// query.
type modelVerdict struct {
	applies bool // the query names a relation the policy designates, in a governed use
	refuse  bool // a governed use names an undesignated relation that returns designated rows
}

func (m relModel) verdict(p modelPolicy) modelVerdict {
	src := m.rowSources()
	deps, unknown := m.viewDeps()
	// A table returns designated rows when it and a table the policy
	// names have a row source in common: D(P) ∩ D(T) ≠ ∅.
	tableShares := func(t int) bool {
		for j, r := range m.rels {
			if !r.view && m.designatedName(p, r.name) && src[j]&src[t] != 0 {
				return true
			}
		}
		return false
	}
	refusing := func(i int) bool {
		rel := m.rels[i]
		if !rel.view {
			return tableShares(i)
		}
		if m.age == ageNoViewReads || unknown[i] {
			return true
		}
		for d := range len(m.rels) {
			if deps[i]&(1<<d) == 0 {
				continue
			}
			if m.designatedName(p, m.rels[d].name) {
				return true
			}
			if !m.rels[d].view && tableShares(d) {
				return true
			}
		}
		return false
	}
	// A conjunct on relation i, which the policy designates, can test
	// another column of a row: i is a MERGE table that mixes columns, or a
	// view over one, or nothing says what the view is over.
	mixed := func(i int) bool {
		if !m.rels[i].view {
			return m.mixesColumns(i)
		}
		for d := range len(m.rels) {
			if (deps[i]&(1<<d) != 0 || m.age == ageNoViewReads || unknown[i]) && m.mixesColumns(d) {
				return true
			}
		}
		return false
	}
	_, kind, uses := m.query()
	var v modelVerdict
	for _, u := range uses {
		if !m.governs(p, kind, u) {
			continue
		}
		name := m.relName(u.rel).Name
		if m.designatedName(p, name) {
			v.applies = true
			// On MySQL it can be a MERGE table that mixes columns.
			v.refuse = v.refuse || m.mysql && m.age == ageNoInheritance
			for i, r := range m.rels {
				if r.name == name && mixed(i) {
					v.refuse = true
				}
			}
			continue
		}
		if m.age == ageNoInheritance {
			// Such a catalog can leave out any relation and any edge, so
			// it says of no name what the query reads: a relation it
			// holds can share the name with one it lacks, a foreign
			// table can be a child, and a CTE's body can read the table
			// that carries the CTE's own name.
			v.refuse = true
			continue
		}
		if u.rel == len(m.rels) {
			// Nothing says what a relation outside the catalog returns.
			// A CTE returns what its body reads, which the other uses
			// account for.
			v.refuse = v.refuse || u.role != roleCTE
			continue
		}
		// The name stands for every relation that carries it.
		for i, r := range m.rels {
			if r.name == name && refusing(i) {
				v.refuse = true
			}
		}
	}
	return v
}

// ---- the model as the implementation sees it ----

func (m relModel) policies() []Policy {
	preds := []Policy{
		{Predicate: "{}.tenant_id = :tenant_id", ParamName: "tenant_id", ParamType: "bigint"},
		{Predicate: "{}.id > :min_id", ParamName: "min_id", ParamType: "bigint"},
		{Predicate: "{}.tenant_id <> 0"},
	}
	var out []Policy
	for i, mp := range m.pols {
		p := preds[i]
		p.Name, p.Kinds = mp.name, mp.kinds
		for _, d := range mp.designated {
			if !slices.Contains(p.Tables, m.rels[d].name) {
				p.Tables = append(p.Tables, m.rels[d].name)
			}
		}
		if len(p.Tables) == 0 {
			p.Tables = []string{"absent_table"}
		}
		out = append(out, p)
	}
	return out
}

// source is the template: the query under its annotations.
func (m relModel) source() string {
	var b strings.Builder
	b.WriteString("-- name: Q :many\n")
	switch {
	case m.optOut == len(m.pols)+1:
		b.WriteString("-- @policy-optout: no_such_policy (model)\n")
	case m.optOut > 0:
		fmt.Fprintf(&b, "-- @policy-optout: %s (model)\n", m.pols[m.optOut-1].name)
	}
	sql, _, _ := m.query()
	return b.String() + sql + "\n"
}

// catalog builds the committed catalog the way a snapshot does: tables
// and direct edges go through the production closures. shuffled changes
// what must not matter: OIDs, the order of tables and of edges, and a
// repeated edge.
func (m relModel) catalog(shuffled bool) *cache.Catalog {
	n := len(m.rels)
	oid := func(i int) uint32 {
		if shuffled {
			return uint32(9000 - 7*i - int(m.perm))
		}
		return uint32(100 + i)
	}
	order := func(idx []int) []int {
		out := slices.Clone(idx)
		if shuffled && len(out) > 0 {
			slices.Reverse(out)
			out = append(out, out[int(m.perm)%len(out)]) // a repeated edge
		}
		return out
	}
	cat := &cache.Catalog{}
	hasChild := make([]bool, n)
	for _, r := range m.rels {
		for _, p := range r.parents {
			hasChild[p] = true
		}
	}
	for i, r := range m.rels {
		var cols []cache.Column
		for c, name := range m.columns(i) {
			cols = append(cols, cache.Column{Name: name, Att: int16(c + 1)})
		}
		cat.Tables = append(cat.Tables, cache.Table{
			Cols:   cols,
			Schema: r.schema, Name: r.name, OID: oid(i), IsView: r.view,
			// The snapshot marks ordinary tables only (relkind 'r').
			HasChildren: hasChild[i] && r.kind == relPlain && !m.mysql,
		})
	}
	slices.SortFunc(cat.Tables, func(a, b cache.Table) int {
		return relNameLess(cache.RelName{Schema: a.Schema, Name: a.Name}, cache.RelName{Schema: b.Schema, Name: b.Name})
	})
	if shuffled {
		slices.Reverse(cat.Tables)
	}
	reads, unknown := map[uint32][]cache.RelName{}, map[uint32]bool{}
	inherits := map[cache.RelName][]cache.RelName{}
	for i, r := range m.rels {
		for _, d := range order(m.usedBy(i)) {
			reads[oid(i)] = append(reads[oid(i)], m.relName(d))
		}
		if r.unknown {
			unknown[oid(i)] = true
		}
		for _, p := range order(r.parents) {
			inherits[m.relName(i)] = append(inherits[m.relName(i)], m.relName(p))
		}
	}
	cat.SetViewReads(reads, unknown)
	cat.SetViewReadsVersion(dialect.ViewReadsVersion(m.profile()))
	cat.SetInherits(inherits)
	cat.Inheritance = dialect.RelationsVersion(m.profile())
	return m.aged(cat)
}

// aged takes out of a catalog what its release did not write yet.
func (m relModel) aged(cat *cache.Catalog) *cache.Catalog {
	switch m.age {
	case ageNoInheritance:
		// Without the record, or with one of an older version, whose edges
		// do not count either.
		if old := int(m.perm) % dialect.RelationsVersion(m.profile()); old > 0 {
			cat.Inheritance = old
		} else {
			cat.Inheritance, cat.Inherits = 0, nil
		}
	case ageNoViewReads:
		cat.ViewReads = false
		for i := range cat.Tables {
			cat.Tables[i].Reads, cat.Tables[i].ReadsUnknown = nil, false
		}
	}
	return cat
}

// catalogFacts is what the catalog says about the relations, without
// what must not matter (OIDs, table order).
type catalogFacts struct {
	Inherits  []cache.Inherit
	Ancestors map[cache.RelName][]cache.RelName
	Reads     map[cache.RelName][]cache.RelName
	Unknown   map[cache.RelName]bool
}

func factsOf(cat *cache.Catalog) catalogFacts {
	f := catalogFacts{
		Inherits: cat.Inherits, Ancestors: cat.InheritedFrom(),
		Reads: map[cache.RelName][]cache.RelName{}, Unknown: map[cache.RelName]bool{},
	}
	for _, t := range cat.Tables {
		n := cache.RelName{Schema: t.Schema, Name: t.Name}
		if len(t.Reads) > 0 {
			f.Reads[n] = t.Reads
		}
		if t.ReadsUnknown {
			f.Unknown[n] = true
		}
	}
	return f
}

// modelFacts is the same, from the model alone.
func (m relModel) facts() catalogFacts {
	f := catalogFacts{
		Ancestors: map[cache.RelName][]cache.RelName{},
		Reads:     map[cache.RelName][]cache.RelName{}, Unknown: map[cache.RelName]bool{},
	}
	names := func(mask uint16) []cache.RelName {
		var out []cache.RelName
		for i := range len(m.rels) {
			if mask&(1<<i) != 0 {
				out = append(out, m.relName(i))
			}
		}
		slices.SortFunc(out, relNameLess)
		return slices.Compact(out)
	}
	src := m.rowSources()
	deps, unknown := m.viewDeps()
	for i, r := range m.rels {
		if r.view {
			if deps[i] != 0 {
				f.Reads[m.relName(i)] = names(deps[i])
			}
			if unknown[i] {
				f.Unknown[m.relName(i)] = true
			}
			continue
		}
		// i's ancestors are the tables that return i's row.
		var anc uint16
		for j := range m.rels {
			if j != i && src[j]&(1<<i) != 0 {
				anc |= 1 << j
			}
		}
		if anc != 0 {
			f.Ancestors[m.relName(i)] = names(anc)
		}
		if len(r.parents) > 0 {
			var direct uint16
			for _, p := range r.parents {
				direct |= 1 << p
			}
			f.Inherits = append(f.Inherits, cache.Inherit{Child: m.relName(i), Parents: names(direct)})
		}
	}
	slices.SortFunc(f.Inherits, func(a, b cache.Inherit) int { return relNameLess(a.Child, b.Child) })
	return f
}

// shape describes the structures a model holds, for the liveness count.
type modelShape struct {
	multipleInheritance, sharedChild, deepInheritance bool
	partition, viewOverView, viewJoin, unknownView    bool
	constantView, twoSchemas, quotedName              bool
	merge, sharedMember, viewOverMerge, mixedColumns  bool // MySQL
}

func (m relModel) shape() modelShape {
	var s modelShape
	src := m.rowSources()
	for i, r := range m.rels {
		s.twoSchemas = s.twoSchemas || r.schema == "alt"
		s.quotedName = s.quotedName || r.name != strings.ToLower(r.name)
		if r.view {
			s.unknownView = s.unknownView || r.unknown
			s.constantView = s.constantView || (len(r.reads) == 0 && !r.unknown)
			s.viewJoin = s.viewJoin || len(r.reads) > 1
			for _, d := range r.reads {
				s.viewOverView = s.viewOverView || m.rels[d].view
				s.viewOverMerge = s.viewOverMerge || m.rels[d].kind == relMerge && src[d] != 1<<d
			}
			continue
		}
		if m.mysql {
			s.merge = s.merge || len(r.parents) > 0
			s.sharedMember = s.sharedMember || len(r.parents) > 1
			s.mixedColumns = s.mixedColumns || m.mixesColumns(i)
			continue
		}
		s.partition = s.partition || r.kind == relPartition
		s.multipleInheritance = s.multipleInheritance || (r.kind == relPlain && len(r.parents) > 1)
		for _, p := range r.parents {
			s.deepInheritance = s.deepInheritance || len(m.rels[p].parents) > 0
		}
		// Two tables, neither above the other, with a common row source.
		for j := range i {
			if !m.rels[j].view && src[i]&src[j] != 0 && src[i]&(1<<j) == 0 && src[j]&(1<<i) == 0 {
				s.sharedChild = true
			}
		}
	}
	return s
}

func (m relModel) String() string {
	var b strings.Builder
	for i, r := range m.rels {
		fmt.Fprintf(&b, "  %d %s.%s", i, r.schema, r.name)
		switch {
		case r.view && r.unknown:
			fmt.Fprintf(&b, " view reads=%v (unknown)", r.reads)
		case r.view:
			fmt.Fprintf(&b, " view reads=%v", r.reads)
		default:
			fmt.Fprintf(&b, " %s parents=%v", [...]string{"table", "partitioned", "partition", "merge"}[r.kind], r.parents)
			if r.swapped {
				b.WriteString(" (tenant_id, id)")
			}
		}
		b.WriteByte('\n')
	}
	for _, p := range m.pols {
		fmt.Fprintf(&b, "  %s designates %v kinds=%v\n", p.name, p.designated, p.kinds)
	}
	fmt.Fprintf(&b, "  mysql=%v age=%d perm=%d rows=%v\n%s", m.mysql, m.age, m.perm, popcounts(m.rowSources()), m.source())
	return b.String()
}

func popcounts(v []uint16) []int {
	out := make([]int, len(v))
	for i, x := range v {
		out[i] = bits.OnesCount16(x)
	}
	return out
}
