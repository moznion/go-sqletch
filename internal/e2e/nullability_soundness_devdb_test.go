//go:build devdb

package e2e_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	"github.com/jackc/pgx/v5"
	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/nullability"
	"github.com/moznion/go-sqletch/internal/rules"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
)

// TestNullabilitySoundnessAdversarial is the deterministic soundness
// oracle for the nullability analyzer (design 05 §1): if Analyze
// reports a column non-nullable, no execution may return NULL there.
//
// Each case pairs a template with seed data engineered to force NULL
// into the suspect column. The check is one-directional and exact:
// a NULL observed in a claimed-non-nullable column is a proven
// soundness violation (never a flake — schema, data, and queries are
// fixed). The reverse (nullable verdict, no NULL observed) is fine:
// false positives cost a pointer, not a panic.
//
// The adversarial cases target the seam between null-extension
// detection (name-based, over the parse tree's FROM list) and column
// provenance (OID-based, from the wire protocol's resorigtbl, which
// resolves THROUGH views, derived tables, and CTEs to base tables).
const nullSoundSchemaSQL = `
DROP SCHEMA IF EXISTS aux CASCADE;
CREATE SCHEMA aux;
CREATE TABLE orgs (
    id   bigint PRIMARY KEY,
    name text NOT NULL
);
CREATE TABLE members (
    id     bigint PRIMARY KEY,
    email  text NOT NULL,
    org_id bigint
);
CREATE VIEW members_orgs AS
  SELECT m.id AS member_id, m.email, o.name AS org_name
  FROM members AS m LEFT JOIN orgs AS o ON o.id = m.org_id;
CREATE TABLE aux.orgs (
    id   bigint PRIMARY KEY,
    name text NOT NULL
);
CREATE TABLE inh_parent (x bigint NOT NULL);
CREATE TABLE inh_child () INHERITS (inh_parent);
ALTER TABLE inh_child ALTER COLUMN x DROP NOT NULL;
-- del_members is dedicated to the data-modifying-CTE case: its DELETE
-- consumes rows, so no other case may read it.
CREATE TABLE del_members (
    id     bigint PRIMARY KEY,
    org_id bigint
);
-- del_members2 likewise, for the DML body that reads a CTE.
CREATE TABLE del_members2 (
    id     bigint PRIMARY KEY,
    org_id bigint
);
-- upd_members is dedicated to the UPDATE … RETURNING case: its UPDATE
-- mutates org_id, so no other case may read it. org_id is nullable so
-- SET org_id = NULL is legal; the IS NOT NULL filter is what the buggy
-- narrowing would (unsoundly) trust.
CREATE TABLE upd_members (
    id     bigint PRIMARY KEY,
    org_id bigint
);
-- The attribute numbers of shrunk start at 2.
CREATE TABLE shrunk (gone int, id bigint NOT NULL, v bigint);
ALTER TABLE shrunk DROP COLUMN gone;
-- User functions whose names Go's Unicode/ASCII lowering turns into a
-- whitelisted builtin's (count, min). PostgreSQL resolves function names
-- exactly (its parser downcases unquoted ASCII only), so these are NOT
-- the builtins and both return NULL.
CREATE FUNCTION "COUNT"(bigint) RETURNS bigint LANGUAGE sql AS 'SELECT NULL::bigint';
CREATE FUNCTION mİn(bigint) RETURNS bigint LANGUAGE sql AS 'SELECT NULL::bigint';
`

const nullSoundSeedSQL = `
INSERT INTO orgs VALUES (1, 'acme');
INSERT INTO members VALUES (1, 'a@example.com', 1), (2, 'b@example.com', NULL);
-- aux.orgs stays empty: every LEFT JOIN against it misses.
INSERT INTO inh_parent VALUES (1);
INSERT INTO inh_child VALUES (NULL);
-- one del_members row whose org_id matches no org: the RIGHT JOIN
-- null-extends orgs, so RETURNING o2.name is NULL.
INSERT INTO del_members VALUES (1, NULL);
INSERT INTO del_members2 VALUES (1, NULL);
-- one upd_members row with a non-null org_id: it passes the
-- org_id IS NOT NULL filter (which tests the OLD row) and the UPDATE
-- sets the NEW row org_id to NULL, so RETURNING org_id is NULL.
INSERT INTO upd_members VALUES (1, 5);
INSERT INTO shrunk VALUES (7, NULL), (8, 9);
`

// nullSoundCase is one template of an adversarial PostgreSQL suite.
type nullSoundCase struct {
	name string
	src  string
	note string
	null string // a column that must come back NULL, or the case proves nothing
	// notNull is a column that must be judged non-nullable.
	notNull string
}

var nullSoundCases = []nullSoundCase{
	{
		name: "control_plain_left_join",
		src: `-- name: ControlLeftJoin :many
SELECT m.email, o.name AS org_name
FROM members AS m LEFT JOIN orgs AS o ON o.id = m.org_id
ORDER BY m.id;
`,
		note: "sanity: direct LEFT JOIN must already be handled (org_name nullable)",
	},
	{
		name: "view_with_internal_left_join",
		src: `-- name: ViaView :many
SELECT v.member_id, v.email, v.org_name
FROM members_orgs AS v
ORDER BY v.member_id;
`,
		note: "provenance resolves through the view to orgs.name (NOT NULL); the view's internal LEFT JOIN is invisible to Relations()",
	},
	{
		name: "derived_table_on_null_side",
		src: `-- name: ViaDerived :many
SELECT m.email, s.name AS org_name
FROM members AS m LEFT JOIN (SELECT o.id, o.name FROM orgs AS o) AS s ON s.id = m.org_id
ORDER BY m.id;
`,
		note: "RangeSubselect yields RelRef{Table:\"\"} — never enters nullableSideOIDs; provenance resolves through to orgs.name",
	},
	{
		name: "cte_on_null_side",
		src: `-- name: ViaCTE :many
WITH s AS (SELECT o.id, o.name FROM orgs AS o)
SELECT m.email, s.name AS org_name
FROM members AS m LEFT JOIN s ON s.id = m.org_id
ORDER BY m.id;
`,
		note: "CTE name resolves to no catalog table — never enters nullableSideOIDs; provenance may resolve through the CTE",
	},
	{
		name: "schema_qualified_name_collision",
		src: `-- name: ViaOtherSchema :many
SELECT m.email, o.name AS org_name
FROM members AS m LEFT JOIN aux.orgs AS o ON o.id = m.org_id
ORDER BY m.id;
`,
		note: "RelRef.Table drops the schema; Lookup(\"orgs\") prefers public.orgs, marking the wrong OID as null-extended",
	},
	{
		name: "group_by_rollup",
		src: `-- name: Rollup :many
SELECT m.email, count(*) AS n
FROM members AS m
GROUP BY ROLLUP(m.email)
ORDER BY m.email NULLS LAST;
`,
		note: "super-aggregate rows null the grouping column even though members.email is NOT NULL",
	},
	{
		name: "total_expression_grouped_by_rollup",
		src: `-- name: RollupTotalExpr :many
SELECT coalesce(m.org_id, 0) AS org, count(*) AS n
FROM members AS m
GROUP BY ROLLUP(coalesce(m.org_id, 0));
`,
		note: "a grouping EXPRESSION is nulled in super-aggregate rows like a grouping column, however total it is",
	},
	{
		name: "total_expression_in_first_union_branch",
		src: `-- name: UnionTotalFirst :many
SELECT count(*) AS v FROM members AS m
UNION ALL
SELECT m2.org_id AS v FROM members AS m2;
`,
		note: "the first branch's total expression says nothing about the other branch's rows",
	},
	{
		name: "union_all_branch_provenance",
		src: `-- name: UnionBranches :many
SELECT m.id AS v FROM members AS m
UNION ALL
SELECT m2.org_id AS v FROM members AS m2
ORDER BY v NULLS LAST;
`,
		note: "empirical: does the wire protocol attribute UNION output to the first branch's members.id (NOT NULL)?",
	},
	// ---- precision-pack edges (design 05 §3a): each case is the
	// escape hatch of a narrowing rule; if the rule ever over-reaches,
	// the execution oracle catches the NULL. ----
	{
		name: "aggregate_without_group_by",
		src: `-- name: EmptySum :many
SELECT sum(m.id) AS s FROM members AS m WHERE m.id > 1000000;
`,
		note: "no GROUP BY: the empty input yields one NULL row — sum must stay nullable",
	},
	{
		name: "aggregate_with_filter_clause",
		src: `-- name: FilteredSum :many
SELECT m.email, sum(m.id) FILTER (WHERE m.id > 1000000) AS s
FROM members AS m GROUP BY m.email;
`,
		note: "FILTER empties every group's aggregated input — sum must stay nullable",
	},
	{
		name: "is_not_null_on_self_join_instance",
		src: `-- name: SelfJoinFilter :many
SELECT m2.org_id FROM members AS m1
JOIN members AS m2 ON m2.id = m1.id + 1
WHERE m1.org_id IS NOT NULL
ORDER BY m2.id;
`,
		note: "IS NOT NULL filters instance m1; the projected m2.org_id shares (SrcRel, SrcAtt) and can still be NULL",
	},
	{
		name: "is_not_null_narrows_left_join",
		src: `-- name: FilteredJoin :many
SELECT m.email, o.name AS org_name
FROM members AS m LEFT JOIN orgs AS o ON o.id = m.org_id
WHERE o.name IS NOT NULL
ORDER BY m.id;
`,
		note: "positive: the skeleton IS NOT NULL narrows org_name past the null-extension — execution must agree",
	},
	{
		name: "grouped_strict_aggregate",
		src: `-- name: GroupedSum :many
SELECT m.email, sum(m.id) AS s, max(m.org_id) AS mo
FROM members AS m GROUP BY m.email
ORDER BY m.email;
`,
		note: "positive: sum over NOT NULL id narrows under GROUP BY; max(org_id) has a nullable argument and must not",
	},
	{
		name: "inheritance_parent_scan",
		src: `-- name: ParentScan :many
SELECT p.x FROM inh_parent AS p ORDER BY p.x NULLS LAST;
`,
		note: "a plain-inheritance child dropped the inherited NOT NULL; the parent scan includes its NULL row",
	},
	{
		name: "inheritance_only_scan",
		src: `-- name: ParentOnlyScan :many
SELECT p.x FROM ONLY inh_parent AS p ORDER BY p.x;
`,
		note: "positive: FROM ONLY excludes children — attnotnull holds and narrowing is allowed",
	},
	// ---- recursive provenance (design 05 §2b) ----
	{
		name: "derived_inner_join_narrows",
		src: `-- name: DerivedInner :many
SELECT m.email, s.name AS org_name
FROM members AS m JOIN (SELECT o.id, o.name FROM orgs AS o) AS s ON s.id = m.org_id
ORDER BY m.id;
`,
		note: "positive: recursion narrows a clean INNER-joined derived table — execution must agree",
	},
	{
		name: "derived_body_left_join",
		src: `-- name: DerivedBodyLeft :many
SELECT s.org_name FROM members AS m
JOIN (SELECT m2.id, o.name AS org_name
      FROM members AS m2 LEFT JOIN orgs AS o ON o.id = m2.org_id) AS s
  ON s.id = m.id
ORDER BY m.id;
`,
		note: "null extension INSIDE the derived body must survive the recursion",
	},
	{
		name: "union_in_derived_with_direct_instance",
		src: `-- name: UnionInDerived :many
SELECT o1.name AS n1, s.v FROM orgs AS o1
JOIN (SELECT o.id AS v FROM orgs AS o UNION ALL SELECT m.org_id FROM members AS m) AS s ON TRUE
ORDER BY o1.id, s.v NULLS LAST;
`,
		note: "empirical: sub-level set-op attribution — poisoning must cover whatever the engine reports",
	},
	{
		name: "recursive_cte",
		src: `-- name: RecCTE :many
WITH RECURSIVE r AS (
  SELECT m.id, m.org_id FROM members AS m
  UNION ALL
  SELECT r.id + 100, r.org_id FROM r WHERE r.id < 100
)
SELECT r.org_id FROM r ORDER BY r.org_id NULLS LAST;
`,
		note: "recursive CTE output must stay conservative",
	},
	{
		name: "cte_inner_join_narrows",
		src: `-- name: CTEInner :many
WITH s AS (SELECT o.id, o.name FROM orgs AS o)
SELECT m.email, s.name AS org_name
FROM members AS m JOIN s ON s.id = m.org_id
ORDER BY m.id;
`,
		note: "positive: recursion narrows a clean INNER-joined CTE — execution must agree",
	},
	{
		name: "forward_cte_reference_base_table",
		src: `-- name: ForwardCTE :many
WITH a AS (
  SELECT o.name AS org_name
  FROM members AS m LEFT JOIN orgs AS o ON o.id = m.org_id
),
orgs AS (SELECT 1 AS one)
SELECT a.org_name
FROM a, public.orgs AS po
WHERE po.id = 1
ORDER BY a.org_name NULLS LAST;
`,
		note: "forward reference: inside `a`, `orgs` binds to the base table (the CTE `orgs` is defined later), null-extended by the LEFT JOIN; analyzing it as the forward CTE drops that hazard and, with the clean public.orgs instance, would unsoundly narrow org_name",
	},
	{
		name: "deeper_forward_cte_reference_base_table",
		src: `-- name: DeeperForwardCTE :many
WITH a AS (
  SELECT o.name AS org_name
  FROM members AS m LEFT JOIN orgs AS o ON o.id = m.org_id
),
orgs AS (SELECT 1 AS one)
SELECT p.org_name
FROM (SELECT a.org_name FROM a) AS p, public.orgs AS po
WHERE po.id = 1
ORDER BY p.org_name NULLS LAST;
`,
		note: "`a` is referenced one level down (inside a derived table); its body scope belongs to the definition site, not the reference site. Rebuilding the body env from the deeper level bound `orgs` to the forward CTE, dropped the LEFT JOIN null-extension, and unsoundly narrowed org_name",
	},
	{
		name: "view_alongside_base_table",
		src: `-- name: ViewPlusBase :many
SELECT v.org_name, o2.name AS other
FROM members_orgs AS v JOIN orgs AS o2 ON o2.id = 1
ORDER BY v.member_id;
`,
		note: "the view attributes org_name through to orgs.name (NOT NULL); the sibling base instance orgs AS o2 grants presence, so without IsView on the PG snapshot the view's invisible internal LEFT JOIN is missed and org_name narrows unsoundly",
	},
	// ---- data-modifying CTE provenance (design 05 §2b) ----
	{
		name: "data_modifying_cte_returning_null_side",
		src: `-- name: DMLCTEPoison :many
WITH m AS (
  DELETE FROM del_members AS m2
  USING orgs AS o2 RIGHT JOIN del_members AS m3 ON o2.id = m3.org_id
  WHERE m2.id = m3.id
  RETURNING o2.name AS oname
)
SELECT o.name AS oname_direct, m.oname
FROM orgs AS o, m
ORDER BY m.oname NULLS LAST;
`,
		note: "PostgreSQL attributes the wCTE column m.oname through GetCTETargetList (the RETURNING list) to orgs.name (NOT NULL), but orgs o2 is the null-extended LEFT operand of the DML's RIGHT JOIN, so RETURNING o2.name is NULL. The clean outer orgs o instance shares that OID; without poisoning the DML body's tables, m.oname narrows unsoundly",
	},
	// ---- a hazardous body reading a CTE (design 05 §2b) ----
	{
		name: "recursive_list_reads_cte",
		src: `-- name: RecListReadsCTE :many
WITH RECURSIVE c AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT c.name FROM members AS m LEFT JOIN c ON c.id = m.org_id)
SELECT d.name FROM d JOIN orgs AS z ON true;
`,
		note: "PostgreSQL attributes d.name through c to orgs.name; poisoning must reach orgs behind the CTE name, or the clean orgs z vouches for it",
		null: "name",
	},
	{
		name: "recursive_list_reads_later_cte",
		src: `-- name: RecListReadsLaterCTE :many
WITH RECURSIVE d AS (SELECT c.name FROM members AS m LEFT JOIN c ON c.id = m.org_id),
     c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT d.name FROM d JOIN orgs AS z ON true;
`,
		note: "WITH RECURSIVE makes later definitions visible too",
		null: "name",
	},
	{
		name: "recursive_list_reads_shadowing_cte",
		src: `-- name: RecListReadsShadowingCTE :many
WITH RECURSIVE del_members AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT c.name FROM members AS m LEFT JOIN del_members AS c ON c.id = m.org_id)
SELECT d.name FROM d JOIN orgs AS z ON true;
`,
		note: "the name is the CTE's, not the base table's",
		null: "name",
	},
	{
		name: "data_modifying_cte_reads_cte",
		src: `-- name: DMLReadsCTE :many
WITH c AS (SELECT o.id, o.name FROM orgs AS o),
     m AS (
  DELETE FROM del_members2 AS m2
  USING c RIGHT JOIN del_members2 AS m3 ON c.id = m3.org_id
  WHERE m2.id = m3.id
  RETURNING c.name AS oname
)
SELECT m.oname FROM orgs AS o, m;
`,
		note: "the DML body reads orgs through the CTE c",
		null: "oname",
	},
	// ---- UPDATE … RETURNING skeleton IS NOT NULL (H1) ----
	{
		name: "update_returning_is_not_null",
		src: `-- name: UpdReturn :many
UPDATE upd_members AS u SET org_id = NULL WHERE u.org_id IS NOT NULL RETURNING u.org_id;
`,
		note: "the WHERE tests the OLD row, RETURNING yields the NEW (NULL) row, so a skeleton `org_id IS NOT NULL` must NOT narrow the returned org_id (UPDATE is exempt from IS NOT NULL narrowing, design 05 §3a.3)",
	},
	// ---- function names compare exactly (design 05 §2, doc 01 keys) ----
	{
		name: "quoted_uppercase_function_is_not_count",
		src: `-- name: QuotedCount :many
SELECT "COUNT"(o.id) AS c FROM orgs AS o ORDER BY o.id;
`,
		note: "`\"COUNT\"` is a user function distinct from count (PostgreSQL function names are case-sensitive once quoted); lowercasing it matched funcWhitelist and narrowed a NULL result",
	},
	{
		name: "non_ascii_function_is_not_min",
		src: `-- name: DotlessMin :many
SELECT mİn(o.id) AS m FROM orgs AS o GROUP BY o.id ORDER BY o.id;
`,
		note: "PostgreSQL keeps `mİn` as written (it downcases ASCII only); Go's ToLower maps İ to i, so the user function matched strictAggs[min] and narrowed a NULL result",
	},
	// ---- a bare IS NOT NULL on a merged column (design 05 §3a) ----
	{
		name: "bare_filter_merged_with_derived",
		src: `-- name: BareFilterDerived :many
SELECT o.id, id AS merged FROM (SELECT m.id FROM members AS m) AS d LEFT JOIN orgs AS o USING (id) WHERE id IS NOT NULL;
`,
		note: "the bare id is d.id, not the null-extended o.id",
		null: "id",
	},
	{
		name: "bare_filter_merged_with_cte_natural",
		src: `-- name: BareFilterNatural :many
WITH d AS (SELECT m.id FROM members AS m) SELECT o.id FROM d NATURAL LEFT JOIN orgs AS o WHERE id IS NOT NULL;
`,
		note: "NATURAL merges id too",
		null: "id",
	},
	{
		name: "bare_filter_merged_in_a_chain",
		src: `-- name: BareFilterChain :many
SELECT o.id FROM (SELECT m.id FROM members AS m) AS d LEFT JOIN (SELECT 1 AS id) AS e USING (id) LEFT JOIN orgs AS o USING (id) WHERE id IS NOT NULL;
`,
		note: "two joins merge id; its value is the leftmost one",
		null: "id",
	},
	{
		name: "bare_filter_merged_on_preserved_side",
		src: `-- name: BareFilterPreserved :many
SELECT m.org_id, d.x FROM members AS m LEFT JOIN (SELECT o.id AS org_id, NULLIF(1, 1) AS x FROM orgs AS o) AS d USING (org_id) WHERE org_id IS NOT NULL;
`,
		note:    "positive: members is the preserved side, so the bare org_id is m.org_id",
		null:    "x",
		notNull: "org_id",
	},
	{
		name: "bare_filter_merged_by_inner_join",
		src: `-- name: BareFilterInner :many
SELECT m.org_id, d.x FROM (SELECT o.id AS org_id, NULLIF(1, 1) AS x FROM orgs AS o) AS d JOIN members AS m USING (org_id) WHERE org_id IS NOT NULL;
`,
		note:    "positive: an inner join makes both columns equal",
		null:    "x",
		notNull: "org_id",
	},
	{
		name: "bare_filter_of_an_unmerged_column",
		src: `-- name: BareFilterUnmerged :many
SELECT o.name, d.x FROM (SELECT m.id, NULLIF(1, 1) AS x FROM members AS m) AS d LEFT JOIN orgs AS o USING (id) WHERE name IS NOT NULL;
`,
		note:    "positive: no join merges name, so it is o.name",
		null:    "x",
		notNull: "name",
	},
	{
		name: "bare_filter_merged_by_right_join",
		src: `-- name: BareFilterRight :many
SELECT o.id FROM orgs AS o RIGHT JOIN (SELECT m.id FROM members AS m) AS d USING (id) WHERE id IS NOT NULL;
`,
		note: "the merged id is the one of the right side",
		null: "id",
	},
	{
		name: "bare_filter_merged_by_full_join",
		src: `-- name: BareFilterFull :many
SELECT o.id FROM orgs AS o FULL JOIN (SELECT m.id FROM members AS m) AS d USING (id) WHERE id IS NOT NULL;
`,
		note: "the merged id is coalesce(o.id, d.id)",
		null: "id",
	},
	{
		name: "using_alias_named_like_a_hidden_relation",
		src: `-- name: HiddenUsingAlias :many
SELECT g.id FROM ((SELECT 1 AS k) AS e LEFT JOIN orgs AS j ON j.id = 99) AS g FULL JOIN (SELECT m.id FROM members AS m) AS c USING (id) AS j WHERE j.id IS NOT NULL;
`,
		note: "j is the USING alias: the alias g hides orgs AS j",
		null: "id",
	},
	{
		name: "derived_table_named_like_a_hidden_relation",
		src: `-- name: HiddenDerived :many
SELECT g.id FROM ((SELECT 1 AS k) AS e LEFT JOIN orgs AS j ON j.id = 99) AS g CROSS JOIN (SELECT m.id FROM members AS m) AS j WHERE j.id IS NOT NULL;
`,
		note: "j is the derived table: the alias g hides orgs AS j",
		null: "id",
	},
	{
		name: "join_group_named_like_a_hidden_relation",
		src: `-- name: HiddenByOwnName :many
SELECT o.id2 FROM ((SELECT m.id FROM members AS m) AS d LEFT JOIN orgs AS o ON o.id = d.id) AS o(id, id2, name) WHERE o.id IS NOT NULL;
`,
		note: "o is the join group, whose column list renames d.id to id and orgs.id to id2",
		null: "id2",
	},
	{
		name: "aggregate_over_a_name_like_a_hidden_relation",
		src: `-- name: HiddenAggregate :many
SELECT max(j.id) AS m FROM (orgs AS j CROSS JOIN (SELECT 1 AS k) AS e) AS g LEFT JOIN (SELECT 99 AS id) AS j ON j.id = g.id GROUP BY g.k;
`,
		note: "max reads the null-extended derived table, not the hidden orgs AS j",
		null: "m",
	},
	{
		name: "filter_on_a_name_from_a_column_list",
		src: `-- name: ColumnListFilter :many
SELECT m.email AS v FROM members AS m(id, org_id, email) WHERE m.org_id IS NOT NULL;
`,
		note: "m.org_id is members.email, and m.email is members.org_id",
		null: "v",
	},
	{
		name: "bare_filter_on_a_name_from_a_column_list",
		src: `-- name: ColumnListBareFilter :many
SELECT email AS v FROM members AS m(id, org_id, email) WHERE org_id IS NOT NULL;
`,
		note: "org_id is members.email, and email is members.org_id",
		null: "v",
	},
	{
		name: "filter_on_a_name_from_a_join_groups_column_list",
		src: `-- name: GroupColumnListFilter :many
SELECT j.email AS v FROM (members AS m CROSS JOIN (SELECT 1 AS one) AS e) AS j(id, org_id, email) WHERE org_id IS NOT NULL;
`,
		note: "org_id is members.email, and email is members.org_id",
		null: "v",
	},
	{
		name: "aggregate_over_a_name_from_a_column_list",
		src: `-- name: ColumnListAggregate :many
SELECT m.id, max(m.email) AS v FROM members AS m(id, org_id, email) GROUP BY m.id;
`,
		note: "m.email is members.org_id",
		null: "v",
	},
	{
		name: "bare_aggregate_over_a_name_from_a_column_list",
		src: `-- name: ColumnListBareAggregate :many
SELECT id, max(email) AS v FROM members AS m(id, org_id, email) GROUP BY id;
`,
		note: "email is members.org_id",
		null: "v",
	},
	{
		name: "column_list_keeps_the_reported_source",
		src: `-- name: ColumnListSource :many
SELECT m.org_id AS v, m.email AS w FROM members AS m(id, org_id, email);
`,
		note:    "PostgreSQL reports m.org_id as members.email whatever its name",
		null:    "w",
		notNull: "v",
	},
	{
		name: "column_list_hides_the_filtered_name",
		src: `-- name: ColumnListBare :many
SELECT o.x FROM (SELECT m.id FROM members AS m) AS d LEFT JOIN orgs AS o(x, name) ON o.x = d.id WHERE id IS NOT NULL;
`,
		note: "orgs has no column id here, so the filter tests d.id",
		null: "x",
	},
	{
		name: "column_list_reuses_the_filtered_name",
		src: `-- name: ColumnListQualified :many
SELECT m.x FROM members AS m(org_id, email, x) WHERE m.org_id IS NOT NULL;
`,
		note: "m.org_id is the real id, m.x the real org_id",
		null: "x",
	},
	{
		name: "column_list_reuses_the_bare_filtered_name",
		src: `-- name: ColumnListReusedBare :many
SELECT x FROM members AS m(org_id, email, x) WHERE org_id IS NOT NULL;
`,
		note: "org_id is the real id, x the real org_id",
		null: "x",
	},
	{
		name: "column_list_after_a_dropped_column",
		src: `-- name: ColumnListDropped :many
SELECT s.id FROM shrunk AS s(v, id) WHERE s.v IS NOT NULL;
`,
		note: "the list skips the dropped column: s.v is the real id, s.id the real v",
		null: "id",
	},
	{
		name: "column_list_merged_by_using",
		src: `-- name: ColumnListUsing :many
SELECT o.k FROM (SELECT m.id AS k, m.id FROM members AS m) AS d LEFT JOIN orgs AS o(k, name) USING (k) WHERE id IS NOT NULL;
`,
		note: "the join merges k; id is d.id alone",
		null: "k",
	},
	{
		name: "column_list_merged_by_natural",
		src: `-- name: ColumnListNatural :many
SELECT m.x FROM members AS m(org_id, email, x) NATURAL JOIN (SELECT o.id AS org_id FROM orgs AS o UNION ALL SELECT 2) AS d WHERE org_id IS NOT NULL;
`,
		note: "the join merges the real id under the name org_id",
		null: "x",
	},
	{
		name: "column_list_on_a_join_group",
		src: `-- name: ColumnListGroup :many
SELECT g.id2 FROM ((SELECT m.id FROM members AS m) AS d LEFT JOIN orgs AS o ON o.id = d.id) AS g(id, id2, name) WHERE id IS NOT NULL;
`,
		note: "g.id is d.id, g.id2 is orgs.id",
		null: "id2",
	},
	{
		name: "aggregate_over_a_name_reused_by_a_column_list",
		src: `-- name: ColumnListAggregate :many
SELECT max(m.id) AS m, max(id) AS n FROM members AS m(k, email, id) GROUP BY m.k;
`,
		note: "m.id is the real org_id",
		null: "m",
	},
	{
		name: "aggregate_over_a_name_reused_by_a_join_group",
		src: `-- name: ColumnListGroupAggregate :many
SELECT max(id) AS m FROM ((SELECT NULL::bigint AS k) AS e CROSS JOIN orgs AS o) AS g(id, id2) GROUP BY name;
`,
		note: "g.id is e.k, not orgs.id",
		null: "m",
	},
	{
		name: "column_list_shorter_than_the_table",
		src: `-- name: ColumnListShort :many
SELECT m.org_id, NULLIF(1, 1) AS x FROM members AS m(k) WHERE m.org_id IS NOT NULL;
`,
		note:    "positive: the columns beyond the list keep their names",
		null:    "x",
		notNull: "org_id",
	},
	{
		name: "column_list_shorter_than_a_table_with_a_dropped_column",
		src: `-- name: ColumnListShortDropped :many
SELECT s.v, NULLIF(1, 1) AS x FROM shrunk AS s(k) CROSS JOIN (SELECT 1 AS one) AS d WHERE v IS NOT NULL;
`,
		note:    "positive: the list names only the real id",
		null:    "x",
		notNull: "v",
	},
	{
		name: "aggregate_beyond_a_column_list",
		src: `-- name: ColumnListShortAggregate :many
SELECT max(m.email) AS e, max(m.org_id) AS x FROM members AS m(k) GROUP BY m.k;
`,
		note:    "positive: m.email is NOT NULL",
		null:    "x",
		notNull: "e",
	},
	{
		name: "aggregate_beyond_a_column_list_without_group_by",
		src: `-- name: ColumnListNoGroup :many
SELECT max(m.email) AS e FROM members AS m(k) WHERE m.k = 99;
`,
		note: "no input row: max is NULL",
		null: "e",
	},
	{
		name: "aggregate_over_a_merged_name_from_a_column_list",
		src: `-- name: ColumnListMergedAggregate :many
SELECT max(id) AS v FROM members AS m(k, email, id) LEFT JOIN orgs AS o USING (id) GROUP BY m.k;
`,
		note: "the merged id is members.org_id",
		null: "v",
	},
	{
		name: "aggregate_beside_merged_column_lists",
		src: `-- name: ColumnListMergedBeside :many
SELECT max(email) AS e, max(org_id) AS x FROM members AS m(k) LEFT JOIN orgs AS o(k) USING (k) GROUP BY k;
`,
		note:    "positive: email is members.email",
		null:    "x",
		notNull: "e",
	},
}

func TestNullabilitySoundnessAdversarial(t *testing.T) {
	runNullSoundCases(t, nullSoundSchemaSQL, nullSoundSeedSQL, nullSoundCases)
}

// runNullSoundCases applies schema and seed to PostgreSQL, takes the
// snapshot, and judges every case by executing it: a NULL in a column
// judged non-nullable is a soundness violation. It returns the snapshot.
//
// teardown statements run when the suite ends, also after a failure: for
// what the schema creates outside the schemas a dev database reset drops.
func runNullSoundCases(t *testing.T, schema, seed string, cases []nullSoundCase, teardown ...string) *cache.Catalog {
	t.Helper()
	conn, ctx := acquireWithSchema(t, schema)
	defer func() {
		for _, sql := range teardown {
			if _, err := conn.Exec(context.Background(), sql); err != nil {
				t.Errorf("teardown %q: %v", sql, err)
			}
		}
	}()
	oracle := postgres.NewOracle(conn)
	if _, err := conn.Exec(ctx, seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := compile(t, tc.src)
			rs, err := ast.Renderings(postgres.Profile{}, q)
			if err != nil {
				t.Fatal(err)
			}
			desc, err := oracle.Describe(ctx, rs[0].SQL)
			if err != nil {
				t.Fatalf("describe: %v", err)
			}
			tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
			if err != nil {
				t.Fatal(err)
			}
			verdict := nullability.Analyze(postgres.Profile{}, tree, rs[0], desc, cat, nil)

			for i, c := range desc.Columns {
				t.Logf("column %d %q: SrcRel=%d SrcAtt=%d -> nullable=%v",
					i, c.Name, c.SrcRel, c.SrcAtt, verdict[i])
			}

			// Execute and record, per column, whether any NULL appears.
			rows, err := conn.Query(ctx, rs[0].SQL)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			sawNull := make([]bool, len(desc.Columns))
			nRows := 0
			for rows.Next() {
				vals, err := rows.Values()
				if err != nil {
					t.Fatal(err)
				}
				nRows++
				for i, v := range vals {
					if v == nil {
						sawNull[i] = true
					}
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if nRows == 0 {
				t.Fatal("seed data produced no rows; the case proves nothing")
			}

			requireNull(t, tc.null, desc, sawNull)
			for i := range verdict {
				if !verdict[i] && sawNull[i] {
					t.Errorf("SOUNDNESS VIOLATION: column %d %q claimed non-nullable but execution returned NULL (%s)",
						i, desc.Columns[i].Name, tc.note)
				}
				if verdict[i] && desc.Columns[i].Name == tc.notNull {
					t.Errorf("column %d %q is judged nullable (%s)", i, tc.notNull, tc.note)
				}
			}
		})
	}
	return cat
}

// PostgreSQL needs no rule for an aggregate without GROUP BY: it rejects any
// column beside one (postgres facade, Aggregates).

// TestNullabilityBuiltinOverload: a user function that shares the name of
// a builtin the analyzer treats as never NULL (count, now) or as a
// strict aggregate (sum, min, max, avg) can win PostgreSQL's overload
// resolution for an unqualified call. count(bigint) is a closer match
// than pg_catalog.count("any"), and max(varchar) than max(text). The
// snapshot records such names and the analyzer grants nothing under them.
func TestNullabilityBuiltinOverload(t *testing.T) {
	const schema = `
DROP SCHEMA IF EXISTS aux CASCADE;
CREATE SCHEMA aux;
CREATE TABLE orgs (
    id   bigint PRIMARY KEY,
    code varchar NOT NULL
);
CREATE FUNCTION count(bigint) RETURNS bigint LANGUAGE sql AS 'SELECT NULL::bigint';
CREATE FUNCTION aux.null_state(varchar, varchar) RETURNS varchar LANGUAGE sql AS 'SELECT NULL::varchar';
CREATE AGGREGATE aux.max(varchar) (SFUNC = aux.null_state, STYPE = varchar);
CREATE FUNCTION helper(bigint) RETURNS bigint LANGUAGE sql AS 'SELECT 1::bigint';
SET search_path = public, aux;
`
	cat := runNullSoundCases(t, schema, "INSERT INTO orgs VALUES (1, 'a');", []nullSoundCase{
		{
			name: "user_count_beats_the_builtin",
			src: `-- name: UserCount :many
SELECT count(o.id) AS n FROM orgs AS o GROUP BY o.id;
`,
			note: "count(bigint) is an exact match; pg_catalog.count takes \"any\"",
			null: "n",
		},
		{
			name: "user_max_beats_the_strict_aggregate",
			src: `-- name: UserMax :many
SELECT max(o.code) AS m FROM orgs AS o GROUP BY o.id;
`,
			note: "the user AGGREGATE max(varchar) is an exact match; pg_catalog.max takes text",
			null: "m",
		},
		{
			name: "builtin_without_a_namesake_stays_total",
			src: `-- name: BuiltinMin :many
SELECT min(o.id) AS lo, now() AS at FROM orgs AS o GROUP BY o.id;
`,
			note:    "positive: no user function is named min",
			notNull: "lo",
		},
	})
	if want := []string{"count", "max"}; !slices.Equal(cat.ShadowedBuiltins, want) {
		t.Errorf("ShadowedBuiltins = %v, want %v (helper is no builtin's namesake)", cat.ShadowedBuiltins, want)
	}
}

// TestNullabilitySearchPath: search_path decides which of two tables of one
// name an unqualified name reads. Here it is app's, not public's.
func TestNullabilitySearchPath(t *testing.T) {
	const drop = "DROP SCHEMA IF EXISTS app CASCADE"
	const schema = drop + `;
CREATE SCHEMA app;
CREATE TABLE users (id bigint PRIMARY KEY, team bigint NOT NULL, score bigint NOT NULL);
CREATE TABLE app.users (id bigint PRIMARY KEY, team bigint NOT NULL, score bigint);
CREATE TABLE teams (id bigint PRIMARY KEY);
CREATE TABLE squads (id bigint PRIMARY KEY);
CREATE VIEW app.squads AS SELECT s.id FROM teams AS t LEFT JOIN public.squads AS s ON s.id = t.id;
SET search_path = app, public;
`
	const seed = `
INSERT INTO public.users VALUES (1, 1, 1);
INSERT INTO app.users VALUES (1, 1, NULL);
INSERT INTO teams VALUES (1), (2);
INSERT INTO public.squads VALUES (1);`
	runNullSoundCases(t, schema, seed, []nullSoundCase{
		{
			name: "strict_aggregate",
			src: `-- name: Top :many
SELECT u.team, max(u.score) AS top FROM users AS u GROUP BY u.team;
`,
			note:    "max reads app.users.score; public.users.score is NOT NULL",
			null:    "top",
			notNull: "team",
		},
		{
			name: "null_extended_beside_the_qualified_table",
			src: `-- name: Beside :many
SELECT a.id AS aid, u.id AS uid FROM app.users AS a LEFT JOIN users AS u ON u.id = a.id + 99;
`,
			note: "both relations are app.users, and only the clean one names it with its schema",
			null: "uid",
		},
		{
			name: "filter_on_the_other_table",
			src: `-- name: Filtered :many
SELECT p.score FROM users AS u JOIN teams AS t ON t.id = u.team LEFT JOIN public.users AS p ON p.id = u.id + 99 WHERE u.team IS NOT NULL;
`,
			note: "the filter is on app.users, the column is public.users'",
			null: "score",
		},
		{
			name: "filter_on_the_only_instance",
			src: `-- name: FilteredOne :many
SELECT u.team, u.id, NULLIF(1, 1) AS n FROM teams AS t LEFT JOIN users AS u ON u.id = t.id WHERE u.team IS NOT NULL;
`,
			note:    "positive: the filter is on whichever users the name reads",
			null:    "n",
			notNull: "team",
		},
		{
			name: "aggregate_of_a_column_not_null_in_both",
			src: `-- name: TopID :many
SELECT max(u.id) AS top, NULLIF(1, 1) AS n FROM users AS u GROUP BY u.team;
`,
			note:    "positive: id is NOT NULL in both tables",
			null:    "n",
			notNull: "top",
		},
		{
			name: "poisoned_through_the_unqualified_name",
			src: `-- name: Poisoned :many
SELECT a.id AS aid, d.id AS did FROM app.users AS a CROSS JOIN (SELECT u.id FROM users AS u GROUP BY GROUPING SETS ((u.id), ())) AS d;
`,
			note: "the grouping sets null app.users.id",
			null: "did",
		},
		{
			name: "plain_columns_keep_their_verdict",
			src: `-- name: Plain :many
SELECT u.id, u.score FROM users AS u;
`,
			note:    "positive: PostgreSQL names the source table of a plain column",
			null:    "score",
			notNull: "id",
		},
		{
			name: "a_view_and_a_table_of_one_name",
			src: `-- name: ViewOrTable :many
SELECT s.id AS sid, p.id AS pid, t.id AS tid FROM squads AS s CROSS JOIN public.squads AS p CROSS JOIN teams AS t;
`,
			note:    "squads is the view, which null-extends public.squads; PostgreSQL names the view as the source",
			null:    "sid",
			notNull: "tid",
		},
		{
			name: "qualified_aggregate",
			src: `-- name: Qualified :many
SELECT max(p.score) AS top, NULLIF(1, 1) AS n FROM public.users AS p GROUP BY p.team;
`,
			note:    "positive: a name with its schema is certain",
			null:    "n",
			notNull: "top",
		},
	}, drop)
}

// TestNullabilityBuiltinOverload_SystemSchema: a superuser's schema file
// can define the function in pg_catalog itself, where the schema says
// nothing about who wrote it. min(boolean) is no builtin (PostgreSQL has
// bool_and), so the function is the one the call resolves to. What the
// snapshot goes by is the function's own identity, not its schema.
func TestNullabilityBuiltinOverload_SystemSchema(t *testing.T) {
	const drop = "DROP FUNCTION IF EXISTS pg_catalog.min(boolean)"
	const schema = drop + `;
CREATE TABLE flags (
    id   bigint PRIMARY KEY,
    flag boolean NOT NULL
);
CREATE FUNCTION pg_catalog.min(boolean) RETURNS boolean LANGUAGE sql AS 'SELECT NULL::boolean';
`
	cat := runNullSoundCases(t, schema, "INSERT INTO flags VALUES (1, true);", []nullSoundCase{
		{
			name: "user_function_in_pg_catalog",
			src: `-- name: SystemMin :many
SELECT min(f.flag) AS m FROM flags AS f GROUP BY f.id, f.flag;
`,
			note: "pg_catalog.min(boolean) is user-defined: its oid is not a system one",
			null: "m",
		},
	}, drop)
	if want := []string{"min"}; !slices.Equal(cat.ShadowedBuiltins, want) {
		t.Errorf("ShadowedBuiltins = %v, want %v", cat.ShadowedBuiltins, want)
	}
}

// TestNullabilityFieldCall: PostgreSQL reads f(x) as the field x.f when
// no function f takes x and x is a row with a field f. now takes no
// argument, and no builtin max/min/sum/avg takes a row (PostgreSQL 16),
// so the call returns the field, NULLs included. count takes "any" and
// stays the aggregate.
func TestNullabilityFieldCall(t *testing.T) {
	const schema = `
CREATE TYPE pair AS (max int, other int);
CREATE TABLE boxes (
    id bigint PRIMARY KEY,
    p  pair NOT NULL
);
`
	runNullSoundCases(t, schema, "INSERT INTO boxes VALUES (1, ROW(NULL, 1));", []nullSoundCase{
		{
			name: "now_of_a_row_is_its_field",
			src: `-- name: NowField :many
SELECT now(s) AS at FROM (SELECT NULL::timestamptz AS now) AS s;
`,
			note: "now(s) is s.now: no function now takes an argument",
			null: "at",
		},
		{
			name: "max_of_a_composite_column_is_its_field",
			src: `-- name: MaxField :many
SELECT max(b.p) AS m FROM boxes AS b GROUP BY b.id, b.p;
`,
			note: "max(pair) does not exist, so max(b.p) is (b.p).max",
			null: "m",
		},
		{
			name: "count_of_a_row_stays_the_aggregate",
			src: `-- name: CountRow :many
SELECT count(b.p) AS n, count(b) AS k, max(b.id) AS hi FROM boxes AS b GROUP BY b.id;
`,
			note:    "positive: count(\"any\") matches a row, and max(bigint) is the builtin",
			notNull: "n",
		},
	})
}

func TestPostgresRejectsColumnBesideImplicitAggregate(t *testing.T) {
	conn, ctx := acquireWithSchema(t, nullSoundSchemaSQL)
	oracle := postgres.NewOracle(conn)
	for _, sql := range []string{
		"SELECT m.email, count(*) AS k FROM members AS m",
		"SELECT m.id, count(*) AS k FROM members AS m WHERE m.id = 99",
		"SELECT m.id FROM members AS m HAVING count(*) >= 0",
		"SELECT m.id FROM members AS m HAVING true",
		"SELECT m.id FROM members AS m ORDER BY count(*)",
		"SELECT m.id, sum(count(*)) OVER () AS k FROM members AS m",
		"SELECT m.id, row_number() OVER (ORDER BY count(*)) AS k FROM members AS m",
		"SELECT m.id, (SELECT count(m.org_id) FROM orgs AS o) AS k FROM members AS m",
		"SELECT d.id FROM (SELECT m.id FROM members AS m HAVING count(*) >= 0) AS d",
		"WITH d AS (SELECT m.id, count(*) AS k FROM members AS m) SELECT d.id FROM d",
	} {
		_, err := oracle.Describe(ctx, sql)
		if err == nil || !strings.Contains(err.Error(), "42803") {
			t.Errorf("%s: error %v, want SQLSTATE 42803", sql, err)
		}
	}
}

// requireNull fails unless execution returned NULL in the named column.
func requireNull(t *testing.T, column string, desc dialect.Desc, sawNull []bool) {
	t.Helper()
	for i, c := range desc.Columns {
		if c.Name == column && sawNull[i] {
			return
		}
	}
	if column != "" {
		t.Fatalf("column %q never returned NULL; the case proves nothing", column)
	}
}

// ---- MySQL ----------------------------------------------------------------

const mysqlNullSoundSchemaSQL = `
DROP VIEW IF EXISTS members_orgs;
DROP VIEW IF EXISTS members_rollup;
DROP VIEW IF EXISTS members_union;
DROP VIEW IF EXISTS members_empty_max;
CREATE TABLE orgs (
    id   BIGINT PRIMARY KEY,
    name VARCHAR(64) NOT NULL
);
CREATE TABLE members (
    id     BIGINT PRIMARY KEY,
    email  VARCHAR(255) NOT NULL,
    org_id BIGINT
);
CREATE TABLE secrets (
    id    BIGINT PRIMARY KEY,
    note  VARCHAR(64),
    label VARCHAR(64) NOT NULL INVISIBLE
);
CREATE TABLE badges (badge BIGINT NOT NULL);
CREATE TABLE teams (org_id BIGINT NOT NULL);
CREATE VIEW members_orgs AS
  SELECT m.id AS member_id, m.email, o.name AS org_name
  FROM members AS m LEFT JOIN orgs AS o ON o.id = m.org_id;
CREATE VIEW members_rollup AS
  SELECT m.email, count(*) AS n
  FROM members AS m GROUP BY m.email WITH ROLLUP;
CREATE VIEW members_union AS
  SELECT m.id AS v FROM members AS m
  UNION ALL
  SELECT m2.org_id FROM members AS m2;
CREATE VIEW members_empty_max AS
  SELECT max(m.id) AS m FROM members AS m WHERE m.id > 1000000;
`

var mysqlNullSoundCases = []struct {
	name string
	src  string
	note string
	null string // a column that must come back NULL, or the case proves nothing
	// notNull is a column that must be judged non-nullable.
	notNull string
	// anyColumn runs the case without ONLY_FULL_GROUP_BY.
	anyColumn bool
}{
	{
		name: "control_plain_left_join",
		src: `-- name: ControlLeftJoin :many
SELECT m.email, o.name AS org_name
FROM members AS m LEFT JOIN orgs AS o ON o.id = m.org_id
ORDER BY m.id;
`,
		note: "sanity: direct LEFT JOIN handling",
	},
	{
		name: "view_with_internal_left_join",
		src: `-- name: ViaView :many
SELECT v.member_id, v.email, v.org_name
FROM members_orgs AS v
ORDER BY v.member_id;
`,
		note: "MERGE views report base tables in org_table",
	},
	{
		name: "derived_table_on_null_side",
		src: `-- name: ViaDerived :many
SELECT m.email, s.name AS org_name
FROM members AS m LEFT JOIN (SELECT o.id, o.name FROM orgs AS o) AS s ON s.id = m.org_id
ORDER BY m.id;
`,
		note: "derived-table org_table attribution",
	},
	{
		name: "cte_on_null_side",
		src: `-- name: ViaCTE :many
WITH s AS (SELECT o.id, o.name FROM orgs AS o)
SELECT m.email, s.name AS org_name
FROM members AS m LEFT JOIN s ON s.id = m.org_id
ORDER BY m.id;
`,
		note: "CTE org_table attribution",
	},
	{
		name: "group_by_with_rollup",
		src: `-- name: Rollup :many
SELECT m.email, count(*) AS n
FROM members AS m
GROUP BY m.email WITH ROLLUP;
`,
		note: "WITH ROLLUP nulls the grouping column",
	},
	{
		name: "total_expression_grouped_with_rollup",
		src: `-- name: RollupTotalExpr :many
SELECT coalesce(m.org_id, 0) AS org, count(*) AS n
FROM members AS m
GROUP BY coalesce(m.org_id, 0) WITH ROLLUP;
`,
		note: "a grouping EXPRESSION is nulled in super-aggregate rows like a grouping column, however total it is",
	},
	// No union case: the MySQL dialect maps TiDB's SetOprStmt to
	// StmtOther, so R1 (SQLETCH103) rejects top-level set operations
	// outright — the vector cannot occur.
	{
		name: "view_body_with_rollup",
		src: `-- name: ViaRollupView :many
SELECT v.email, v.n
FROM members_rollup AS v;
`,
		note: "the view's WITH ROLLUP nulls email in super-aggregate rows; is information_schema is_nullable trustworthy?",
	},
	{
		name: "view_body_with_union",
		src: `-- name: ViaUnionView :many
SELECT v.v
FROM members_union AS v;
`,
		note: "the view's second UNION branch supplies nullable org_id; is information_schema is_nullable trustworthy?",
	},
	{
		name: "view_body_empty_aggregate",
		src: `-- name: ViaEmptyMaxView :many
SELECT v.m
FROM members_empty_max AS v;
`,
		note: "max() over an empty input yields one NULL row; is information_schema is_nullable trustworthy?",
	},
	{
		name: "view_alongside_base_table",
		src: `-- name: ViewPlusBase :many
SELECT v.org_name, o2.name AS other
FROM members_orgs AS v JOIN orgs AS o2 ON o2.id = 1
ORDER BY v.member_id;
`,
		note: "the view attributes org_name through to orgs.name (NOT NULL); the sibling base instance orgs AS o2 grants presence, so without IsView on the MySQL snapshot the view's invisible internal LEFT JOIN is missed and org_name narrows unsoundly",
	},
	{
		name: "recursive_list_reads_cte",
		src: `-- name: RecListReadsCTE :many
WITH RECURSIVE c AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT DISTINCT c.name FROM members AS m LEFT JOIN c ON c.id = m.org_id)
SELECT d.name FROM d JOIN orgs AS z ON 1 = 1;
`,
		note: "MySQL materializes d (DISTINCT) and attributes its column to orgs.name; poisoning must reach orgs behind the CTE name c",
		null: "name",
	},
	// ---- sources MySQL reports by name (design 05 §2a) ----
	{
		name: "derived_distinct_renames",
		src: `-- name: DerivedDistinctRenames :many
SELECT d.id FROM (SELECT DISTINCT m.org_id AS id FROM members AS m) AS d;
`,
		note: "MySQL materializes d and reports members.id, the output name, for a value that comes from members.org_id",
		null: "id",
	},
	{
		name: "derived_limit_renames",
		src: `-- name: DerivedLimitRenames :many
SELECT d.id FROM (SELECT m.org_id AS id FROM members AS m ORDER BY m.email LIMIT 10) AS d;
`,
		note: "LIMIT materializes too",
		null: "id",
	},
	{
		name: "derived_group_by_renames",
		src: `-- name: DerivedGroupByRenames :many
SELECT d.id, d.n FROM (SELECT m.org_id AS id, count(*) AS n FROM members AS m GROUP BY m.org_id) AS d;
`,
		note: "GROUP BY materializes too",
		null: "id",
	},
	{
		name: "derived_window_renames",
		src: `-- name: DerivedWindowRenames :many
SELECT d.id FROM (SELECT m.org_id AS id, count(*) OVER () AS n FROM members AS m) AS d;
`,
		note: "a window function materializes too",
		null: "id",
	},
	{
		name: "derived_sublink_renames",
		src: `-- name: DerivedSublinkRenames :many
SELECT d.id FROM (SELECT m.org_id AS id, (SELECT o.name FROM orgs AS o WHERE o.id = m.id) AS n FROM members AS m) AS d;
`,
		note: "a scalar subquery in the select list materializes too",
		null: "id",
	},
	{
		name: "cte_renames",
		src: `-- name: CTERenames :many
WITH d AS (SELECT DISTINCT m.org_id AS id FROM members AS m) SELECT d.id FROM d;
`,
		note: "a materialized CTE is reported like a derived table",
		null: "id",
	},
	{
		name: "cte_column_list_renames",
		src: `-- name: CTEColumnListRenames :many
WITH d(id) AS (SELECT DISTINCT m.org_id FROM members AS m) SELECT d.id FROM d;
`,
		note: "the output name comes from the CTE's column list",
		null: "id",
	},
	{
		name: "lateral_column_list_renames",
		src: `-- name: LateralColumnListRenames :many
SELECT l.id FROM orgs AS o JOIN LATERAL (SELECT DISTINCT m.org_id FROM members AS m) AS l(id) ON 1 = 1;
`,
		note: "the output name comes from the derived table's column list",
		null: "id",
	},
	{
		name: "derived_renames_twice",
		src: `-- name: DerivedRenamesTwice :many
SELECT d.id FROM (SELECT DISTINCT e.email AS id FROM (SELECT DISTINCT m.org_id AS email FROM members AS m) AS e) AS d;
`,
		note: "both levels rename: members.email inside, members.id outside",
		null: "id",
	},
	{
		name: "star_over_renaming_body",
		src: `-- name: StarOverRenames :many
SELECT * FROM (SELECT DISTINCT m.org_id AS id FROM members AS m) AS d;
`,
		note: "the star expands to the renamed output",
		null: "id",
	},
	{
		name: "unary_plus_over_renaming_body",
		src: `-- name: UnaryPlusOverRenames :many
SELECT +d.id AS id FROM (SELECT DISTINCT m.org_id AS id FROM members AS m) AS d;
`,
		note: "MySQL reports the operand's source for a unary plus",
		null: "id",
	},
	{
		name: "cte_named_like_a_table",
		src: `-- name: CTENamedLikeTable :many
WITH orgs AS (SELECT DISTINCT o.id, NULLIF(1, 1) AS name FROM orgs AS o),
     d AS (SELECT DISTINCT orgs.name FROM orgs)
SELECT d.name FROM d;
`,
		note: "MySQL reports the CTE's name as the table: orgs.name, for an expression",
		null: "name",
	},
	{
		name: "derived_alias_named_like_a_table",
		src: `-- name: DerivedAliasNamedLikeTable :many
SELECT q.name
FROM (SELECT orgs.name FROM (SELECT DISTINCT m.id, NULLIF(1, 1) AS name FROM members AS m) AS orgs) AS q
JOIN orgs AS z ON 1 = 1;
`,
		note: "MySQL merges q and reports the inner alias as the table: orgs.name, for an expression",
		null: "name",
	},
	{
		name: "table_alias_named_like_a_table",
		src: `-- name: TableAliasNamedLikeTable :many
SELECT q.name
FROM (SELECT orgs.org_id AS name FROM members AS orgs) AS q
JOIN orgs AS z ON 1 = 1;
`,
		note: "MySQL merges q and reports the alias orgs of members as the table",
		null: "name",
	},
	{
		name: "star_omits_invisible_column",
		src: `-- name: StarOmitsInvisible :many
SELECT label FROM (SELECT DISTINCT s.note AS label FROM secrets AS s) AS d
JOIN (SELECT * FROM secrets) AS e ON 1 = 1;
`,
		note: "the catalog lists secrets.label, but a star omits it: label is the renamed note, not a merged column",
		null: "label",
	},
	{
		name: "star_over_rebound_cte",
		src: `-- name: StarOverReboundCTE :many
WITH k AS (SELECT * FROM members),
     d AS (WITH members AS (SELECT orgs.id, orgs.org_id AS name FROM members AS orgs) SELECT * FROM k)
SELECT * FROM d JOIN (SELECT DISTINCT o.name FROM orgs AS o) AS e ON 1 = 1;
`,
		note: "k's star has the columns of the nested members, whose alias orgs MySQL reports as the table",
		null: "name",
	},
	{
		name: "cte_list_over_natural_right_join",
		src: `-- name: CteListOverNaturalRightJoin :many
WITH d(a, b, email, c) AS (SELECT * FROM badges NATURAL RIGHT JOIN members) SELECT d.email FROM d;
`,
		note: "the star lists the right side first, so the list names org_id email; the written order has members.email there",
		null: "email",
	},
	{
		name: "cte_list_over_right_join_below_using",
		src: `-- name: CteListOverRightJoinBelowUsing :many
WITH d(a, b, email, c, e) AS (SELECT * FROM badges RIGHT JOIN members ON 1 = 1 LEFT JOIN orgs USING (id)) SELECT d.email FROM d;
`,
		note: "a RIGHT JOIN below USING changes the order too",
		null: "email",
	},
	{
		name: "star_over_natural_right_join",
		src: `-- name: StarOverNaturalRightJoin :many
SELECT * FROM badges NATURAL RIGHT JOIN (SELECT DISTINCT m.org_id AS id FROM members AS m) AS d;
`,
		note: "the renamed column comes first, where the written order has badges.badge",
		null: "id",
	},
	{
		name: "swapped_lateral_column_list",
		src: `-- name: SwappedLateralColumnList :many
SELECT l.email FROM orgs AS o JOIN LATERAL (SELECT DISTINCT m.org_id, m.email FROM members AS m) AS l(email, org_id) ON 1 = 1;
`,
		note: "the list swaps the names, so the body alone would confirm members.email",
		null: "email",
	},
	{
		name: "cte_list_over_invisible_column",
		src: `-- name: CteListOverInvisibleColumn :many
WITH d(id, label) AS (SELECT DISTINCT * FROM secrets) SELECT d.id, d.label FROM d;
`,
		note: "the catalog lists note, label and the star only note, so the list names note label",
		null: "label",
	},
	{
		name: "lateral_reads_outer_column_past_a_star",
		src: `-- name: LateralReadsOuterColumnPastAStar :many
SELECT l.label FROM (SELECT DISTINCT s.note AS label FROM secrets AS s) AS d
JOIN LATERAL (SELECT DISTINCT label FROM (SELECT * FROM secrets LIMIT 5) AS e) AS l ON 1 = 1;
`,
		note: "e has no label, so the name is d.label",
		null: "label",
	},
	{
		name: "grouped_subquery_reports_an_alias",
		src: `-- name: GroupedSubqueryReportsAnAlias :many
SELECT (SELECT teams.org_id) AS v FROM members AS teams JOIN teams AS t ON 1 = 1
GROUP BY (SELECT teams.org_id);
`,
		note: "MySQL reports the alias teams of members as the table",
		null: "v",
	},
	{
		name: "subquery_to_derived",
		src: `-- name: SubqueryToDerived :many
SELECT /*+ SET_VAR(optimizer_switch='subquery_to_derived=on') */ m.id, (SELECT o.id FROM orgs AS o WHERE o.id = m.org_id) AS org_id
FROM members AS m JOIN orgs AS z ON 1 = 1;
`,
		note:    "with this switch MySQL reports the source of a scalar subquery",
		null:    "org_id",
		notNull: "id",
	},
	{
		name: "star_with_a_merged_column",
		src: `-- name: StarWithAMergedColumn :many
SELECT * FROM members AS m LEFT JOIN (SELECT o.id, count(*) AS c FROM orgs AS o GROUP BY o.id) AS x USING (id);
`,
		note:    "positive: the merged column comes first, and is counted once",
		null:    "c",
		notNull: "id",
	},
	{
		name: "passed_through_beside_renamed",
		src: `-- name: PassedThroughBesideRenamed :many
SELECT d.id, d.email FROM (SELECT DISTINCT m.org_id AS id, m.email FROM members AS m) AS d;
`,
		note:    "positive: email keeps its name through the body, so the report is its source",
		null:    "id",
		notNull: "email",
	},
	{
		name: "star_passes_through",
		src: `-- name: StarPassesThrough :many
SELECT d.* FROM (SELECT DISTINCT * FROM members) AS d;
`,
		note:    "positive: stars keep the names",
		null:    "org_id",
		notNull: "email",
	},
	{
		name: "implicit_aggregate",
		src: `-- name: ImplicitAggregate :many
SELECT m.email, count(*) AS k FROM members AS m WHERE m.id > 99;
`,
		note:      "no row matches, yet an aggregate without GROUP BY returns one",
		null:      "email",
		notNull:   "k",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_is_not_null",
		src: `-- name: ImplicitAggregateFiltered :many
SELECT m.org_id, max(m.id) + 1 AS k FROM members AS m WHERE m.org_id IS NOT NULL AND m.id > 99;
`,
		note:      "the filter says nothing about a row that comes from no input row",
		null:      "org_id",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_star",
		src: `-- name: ImplicitAggregateStar :many
SELECT m.*, count(*) AS k FROM members AS m WHERE m.id > 99;
`,
		note:      "a star is a list of bare columns",
		null:      "email",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_in_window",
		src: `-- name: ImplicitAggregateWindow :many
SELECT m.email, row_number() OVER (ORDER BY count(*)) AS k FROM members AS m WHERE m.id > 99;
`,
		note:      "the aggregate stands only in a window definition",
		null:      "email",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_derived_table",
		src: `-- name: ImplicitAggregateDerived :many
SELECT d.email FROM (SELECT m.email, count(*) AS k FROM members AS m WHERE m.id > 99) AS d JOIN members AS z ON 1 = 1;
`,
		note:      "a clean instance of members must not vouch for the one in the body",
		null:      "email",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_cte",
		src: `-- name: ImplicitAggregateCTE :many
WITH d AS (SELECT m.email, count(*) AS k FROM members AS m WHERE m.id > 99) SELECT d.email FROM d;
`,
		note:      "the same in a CTE",
		null:      "email",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_in_subquery",
		src: `-- name: ImplicitAggregateSubquery :many
SELECT m.email, (SELECT count(m.id) FROM orgs AS o) AS k FROM members AS m WHERE m.id > 99;
`,
		note:      "count(m.id) reads only outer columns, so it is an aggregate of the outer query",
		null:      "email",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_two_subqueries_down",
		src: `-- name: ImplicitAggregateDeep :many
SELECT m.email, (SELECT (SELECT max(m.id) FROM orgs AS p) FROM orgs AS o) AS k FROM members AS m WHERE m.id > 99;
`,
		note:      "it belongs to the outer query from any depth",
		null:      "email",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_beside_a_local_subquery",
		src: `-- name: ImplicitAggregateArgument :many
SELECT m.email, (SELECT count((SELECT o.id FROM orgs AS o LIMIT 1) + m.id) FROM orgs AS p) AS k FROM members AS m WHERE m.id > 99;
`,
		note:      "a column of a subquery in the argument does not bind the aggregate",
		null:      "email",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_shadowed_table",
		src: `-- name: ImplicitAggregateShadowed :many
WITH orgs AS (SELECT 1 AS q) SELECT m.id, (SELECT max(email) FROM orgs) AS k FROM members AS m WHERE m.id > 99;
`,
		note:      "the CTE has no column email, so the name is the outer one",
		null:      "id",
		anyColumn: true,
	},
	{
		name: "subquery_aggregates_its_own_columns",
		src: `-- name: SubqueryAggregate :many
SELECT m.org_id, m.email, (SELECT max(name) FROM orgs) AS k FROM members AS m;
`,
		note:    "positive: max(name) belongs to the subquery",
		null:    "org_id",
		notNull: "email",
	},
	{
		name: "derived_table_of_aggregates",
		src: `-- name: DerivedAggregates :many
SELECT m.org_id, m.email, d.k FROM members AS m JOIN (SELECT count(*) AS k FROM members AS z WHERE z.id > 99) AS d ON 1 = 1;
`,
		note:    "positive: the body exposes no column of members",
		null:    "org_id",
		notNull: "email",
	},
	{
		name: "grouped_by_a_constant",
		src: `-- name: GroupedByConstant :many
SELECT m.org_id, m.email, count(*) AS k FROM members AS m GROUP BY m.id + 0;
`,
		note:      "positive: any GROUP BY gives no row without input",
		null:      "org_id",
		notNull:   "email",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_constant_column",
		src: `-- name: ImplicitAggregateConstant :many
SELECT m.id, count(*) AS k FROM members AS m WHERE m.id = 99;
`,
		note:    "ONLY_FULL_GROUP_BY accepts a column that the filter fixes",
		null:    "id",
		notNull: "k",
	},
	{
		name: "implicit_aggregate_dependent_column",
		src: `-- name: ImplicitAggregateDependent :many
SELECT m.email, count(*) AS k FROM members AS m WHERE m.id = 99;
`,
		note:    "and one that depends on such a column",
		null:    "email",
		notNull: "k",
	},
	{
		name: "implicit_aggregate_having",
		src: `-- name: ImplicitAggregateHaving :many
SELECT m.id FROM members AS m WHERE m.id = 99 HAVING count(*) >= 0;
`,
		note: "an aggregate in HAVING is enough",
		null: "id",
	},
	{
		name: "implicit_aggregate_having_derived_table",
		src: `-- name: ImplicitAggregateHavingDerived :many
SELECT d.id FROM (SELECT m.id FROM members AS m WHERE 1 = 0 HAVING count(*) >= 0) AS d;
`,
		note:      "the same in a derived table",
		null:      "id",
		anyColumn: true,
	},
	{
		name: "implicit_aggregate_having_subquery",
		src: `-- name: ImplicitAggregateHavingSubquery :many
SELECT m.id FROM members AS m WHERE m.id = 99 HAVING EXISTS (SELECT count(m.org_id));
`,
		note: "the aggregate of the outer query stands in a subquery of HAVING",
		null: "id",
	},
	{
		name: "implicit_aggregate_st_collect",
		src: `-- name: ImplicitAggregateCollect :many
SELECT m.id, ST_AsText(ST_Collect(ST_GeomFromText('POINT(1 1)'))) AS k FROM members AS m WHERE m.id = 99;
`,
		note: "ST_COLLECT is an aggregate",
		null: "id",
	},
	{
		name: "subquery_aggregates_a_star_column",
		src: `-- name: SubqueryAggregateStar :many
WITH c AS (SELECT * FROM orgs) SELECT m.org_id, m.email, (SELECT max(c.name) FROM c) AS k FROM members AS m;
`,
		note:    "positive: only the subquery has a relation c",
		null:    "org_id",
		notNull: "email",
	},
	{
		name: "implicit_aggregate_in_subquery_where",
		src: `-- name: ImplicitAggregateInSubqueryWhere :many
SELECT m.id, (SELECT 1 FROM orgs AS o WHERE count(*) >= 0 LIMIT 1) AS k FROM members AS m WHERE m.id = 99;
`,
		note: "a WHERE clause cannot aggregate, so count(*) belongs to the outer query",
		null: "id",
	},
	{
		name: "implicit_aggregate_in_subquery_on",
		src: `-- name: ImplicitAggregateInSubqueryOn :many
SELECT m.id, (SELECT 1 FROM orgs AS o JOIN orgs AS p ON count(*) >= 0 LIMIT 1) AS k FROM members AS m WHERE m.id = 99;
`,
		note: "nor can an ON condition",
		null: "id",
	},
	{
		name: "implicit_aggregate_in_subquery_values",
		src: `-- name: ImplicitAggregateInSubqueryValues :many
SELECT m.id, (VALUES ROW(count(*))) AS k FROM members AS m WHERE m.id = 99;
`,
		note: "nor can VALUES",
		null: "id",
	},
	{
		name: "implicit_aggregate_in_where_under_having",
		src: `-- name: ImplicitAggregateInWhereUnderHaving :many
SELECT m.id FROM members AS m WHERE m.id = 99 HAVING EXISTS (SELECT 1 FROM orgs AS o WHERE count(*) = 0);
`,
		note: "the same in a subquery of HAVING",
		null: "id",
	},
	{
		name: "implicit_aggregate_in_where_two_subqueries_down",
		src: `-- name: ImplicitAggregateInWhereTwoSubqueriesDown :many
SELECT m.id, (SELECT 1 FROM orgs AS o WHERE EXISTS (SELECT 1 FROM orgs AS p WHERE count(*) >= 0) LIMIT 1) AS k FROM members AS m WHERE m.id = 99;
`,
		note: "the query between the two cannot aggregate there either",
		null: "id",
	},
	{
		name: "implicit_aggregate_in_cte_where",
		src: `-- name: ImplicitAggregateInCteWhere :many
WITH c AS (SELECT 1 AS q FROM orgs WHERE count(*) >= 0) SELECT m.id, (SELECT q FROM c LIMIT 1) AS k FROM members AS m WHERE m.id = 99;
`,
		note: "count(*) moves from the CTE to the query around the subquery that reads it",
		null: "id",
	},
	{
		name: "having_without_aggregate",
		src: `-- name: HavingAlone :many
SELECT m.org_id, m.email FROM members AS m HAVING m.email > '';
`,
		note:    "positive: HAVING alone does not aggregate",
		null:    "org_id",
		notNull: "email",
	},
	{
		name: "any_value",
		src: `-- name: AnyValue :many
SELECT m.org_id, m.email, any_value(m.id) AS k FROM members AS m;
`,
		note:    "positive: ANY_VALUE is no aggregate",
		null:    "org_id",
		notNull: "email",
	},
	// ---- a bare IS NOT NULL on a merged column (design 05 §3a) ----
	{
		name: "bare_filter_merged_with_derived",
		src: `-- name: BareFilterDerived :many
SELECT o.id, id AS merged FROM (SELECT m.id FROM members AS m) AS d LEFT JOIN orgs AS o USING (id) WHERE id IS NOT NULL;
`,
		note: "the bare id is d.id, not the null-extended o.id",
		null: "id",
	},
	{
		name: "bare_filter_merged_with_cte_natural",
		src: `-- name: BareFilterNatural :many
WITH d AS (SELECT m.id FROM members AS m) SELECT o.id FROM d NATURAL LEFT JOIN orgs AS o WHERE id IS NOT NULL;
`,
		note: "NATURAL merges id too",
		null: "id",
	},
	{
		name: "bare_filter_merged_in_a_chain",
		src: `-- name: BareFilterChain :many
SELECT o.id FROM (SELECT m.id FROM members AS m) AS d LEFT JOIN (SELECT 1 AS id) AS e USING (id) LEFT JOIN orgs AS o USING (id) WHERE id IS NOT NULL;
`,
		note: "two joins merge id; its value is the leftmost one",
		null: "id",
	},
	{
		name: "bare_filter_merged_on_preserved_side",
		src: `-- name: BareFilterPreserved :many
SELECT m.org_id, d.x FROM members AS m LEFT JOIN (SELECT o.id AS org_id, NULLIF(1, 1) AS x FROM orgs AS o) AS d USING (org_id) WHERE org_id IS NOT NULL;
`,
		note:    "positive: members is the preserved side, so the bare org_id is m.org_id",
		null:    "x",
		notNull: "org_id",
	},
	{
		name: "bare_filter_merged_by_inner_join",
		src: `-- name: BareFilterInner :many
SELECT m.org_id, d.x FROM (SELECT o.id AS org_id, NULLIF(1, 1) AS x FROM orgs AS o) AS d JOIN members AS m USING (org_id) WHERE org_id IS NOT NULL;
`,
		note:    "positive: an inner join makes both columns equal",
		null:    "x",
		notNull: "org_id",
	},
	{
		name: "bare_filter_of_an_unmerged_column",
		src: `-- name: BareFilterUnmerged :many
SELECT o.name, d.x FROM (SELECT m.id, NULLIF(1, 1) AS x FROM members AS m) AS d LEFT JOIN orgs AS o USING (id) WHERE name IS NOT NULL;
`,
		note:    "positive: no join merges name, so it is o.name",
		null:    "x",
		notNull: "name",
	},
	{
		name: "bare_filter_merged_by_right_join",
		src: `-- name: BareFilterRight :many
SELECT o.id FROM orgs AS o RIGHT JOIN (SELECT m.id FROM members AS m) AS d USING (id) WHERE id IS NOT NULL;
`,
		note: "the merged id is the one of the right side",
		null: "id",
	},
	{
		name: "star_over_a_right_join_the_parser_turns_around",
		src: `-- name: StarSwapped :many
SELECT * FROM badges AS b CROSS JOIN (orgs AS o RIGHT JOIN (SELECT DISTINCT m.org_id AS id, m.email FROM members AS m) AS d ON o.id = d.id + 99) LEFT JOIN teams AS t ON t.org_id = 99;
`,
		note: "the server lists o before d, the parse tree d before o; d.id is org_id, reported as members.id",
		null: "id",
	},
	{
		name: "star_over_a_parenthesized_left_join",
		src: `-- name: StarWritten :many
SELECT * FROM badges AS b CROSS JOIN ((SELECT DISTINCT m.id, m.org_id FROM members AS m) AS d LEFT JOIN orgs AS o ON o.id = 99) LEFT JOIN teams AS t ON t.org_id = 99;
`,
		note:    "positive: the parser keeps the operands of a left join",
		null:    "name",
		notNull: "badge",
	},
}

func TestMySQLNullabilitySoundnessAdversarial(t *testing.T) {
	conn, ctx := acquireMySQLWithSchema(t, mysqlNullSoundSchemaSQL)
	oracle := mysql.NewOracle(conn)
	for _, stmt := range []string{
		"INSERT INTO orgs VALUES (1, 'acme')",
		"INSERT INTO members VALUES (1, 'a@example.com', 1), (2, 'b@example.com', NULL)",
		"INSERT INTO secrets (id, note, label) VALUES (1, NULL, 'x')",
		"INSERT INTO badges VALUES (7)",
		"INSERT INTO teams VALUES (1)",
	} {
		if _, err := conn.Execute(stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range mysqlNullSoundCases {
		t.Run(tc.name, func(t *testing.T) {
			q := compileMySQL(t, tc.src)
			rs, err := ast.Renderings(mysql.Profile{}, q)
			if err != nil {
				t.Fatal(err)
			}
			mode := "DEFAULT"
			if tc.anyColumn {
				mode = "''"
			}
			if _, err := conn.Execute("SET SESSION sql_mode = " + mode); err != nil {
				t.Fatal(err)
			}
			desc, err := oracle.Describe(ctx, rs[0].SQL)
			if err != nil {
				t.Fatalf("describe: %v", err)
			}
			tree, err := mysql.Frontend{}.Parse(rs[0].SQL)
			if err != nil {
				t.Fatal(err)
			}
			verdict := nullability.Analyze(mysql.Profile{}, tree, rs[0], desc, cat, nil)
			for i, c := range desc.Columns {
				t.Logf("column %d %q: SrcRel=%d SrcAtt=%d -> nullable=%v",
					i, c.Name, c.SrcRel, c.SrcAtt, verdict[i])
			}

			res, err := conn.Execute(rs[0].SQL)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			defer res.Close()
			if len(res.Values) == 0 {
				t.Fatal("seed data produced no rows; the case proves nothing")
			}
			sawNull := make([]bool, len(desc.Columns))
			for _, row := range res.Values {
				for i := range row {
					if i < len(sawNull) && row[i].Value() == nil {
						sawNull[i] = true
					}
				}
			}
			requireNull(t, tc.null, desc, sawNull)
			for i := range verdict {
				if !verdict[i] && sawNull[i] {
					t.Errorf("SOUNDNESS VIOLATION: column %d %q claimed non-nullable but execution returned NULL (%s)",
						i, desc.Columns[i].Name, tc.note)
				}
				if verdict[i] && desc.Columns[i].Name == tc.notNull {
					t.Errorf("column %d %q is judged nullable (%s)", i, tc.notNull, tc.note)
				}
			}
		})
	}
}

// TestMySQLStoredFunctionNeverShadowsBuiltin: MySQL resolves a call in a
// builtin's own spelling to the builtin even when the default database holds a
// stored function of the same name, and every other spelling (a qualified or
// quoted name, a space after count) to the stored one. So the verdicts need no
// record of user functions there, only the spelling.
func TestMySQLStoredFunctionNeverShadowsBuiltin(t *testing.T) {
	// The dev database user may create a stored function only when the
	// server trusts function creators, so this test always starts its own
	// container.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	ctr, err := tcmysql.Run(ctx, "mysql:8.4",
		tcmysql.WithDatabase("sqletch"), tcmysql.WithUsername("sqletch"), tcmysql.WithPassword("sqletch"),
		testcontainers.WithCmd("--log-bin-trust-function-creators=1"))
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := ctr.ConnectionString(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN: dsn, AllowDestructive: true, ServerVersion: "8.4", SchemaSQL: []string{
			"CREATE TABLE orgs (id bigint PRIMARY KEY, name varchar(64) NOT NULL);\n" +
				"CREATE FUNCTION `count` (x bigint) RETURNS bigint DETERMINISTIC RETURN NULL;\n" +
				"CREATE FUNCTION `now` () RETURNS datetime DETERMINISTIC RETURN NULL;\n" +
				"CREATE FUNCTION `coalesce` (x bigint, y bigint) RETURNS bigint DETERMINISTIC RETURN NULL;\n" +
				"CREATE FUNCTION `max` (x varchar(64)) RETURNS varchar(64) DETERMINISTIC RETURN NULL;\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	oracle := mysql.NewOracle(conn)
	if _, err := conn.Execute("INSERT INTO orgs VALUES (1, 'acme')"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The stored functions exist and do return NULL when they are the
	// ones called.
	res, err := conn.Execute("SELECT DATABASE()")
	if err != nil {
		t.Fatal(err)
	}
	db := strings.Clone(string(res.Values[0][0].AsString()))
	res.Close()
	qual := "`" + db + "`."
	stored, err := conn.Execute("SELECT " + qual + "`count`(1), " + qual + "`now`(), " + qual + "`max`('a')")
	if err != nil {
		t.Fatalf("the stored functions must be callable with their schema: %v", err)
	}
	for i, v := range stored.Values[0] {
		if v.Value() != nil {
			t.Fatalf("stored function %d returned %v, want NULL; the test proves nothing", i, v.Value())
		}
	}
	stored.Close()

	q := compileMySQL(t, `-- name: Builtins :many
-- @column n: bigint
-- @column at: datetime
-- @column m: varchar
-- @column c: bigint
-- @column cs: bigint
SELECT count(o.id) AS n, now() AS at, max(o.name) AS m, coalesce(NULL, 1) AS c, coalesce (NULL, 1) AS cs FROM orgs AS o GROUP BY o.id;
`)
	rs, err := ast.Renderings(mysql.Profile{}, q)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := oracle.Describe(ctx, rs[0].SQL)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	tree, err := mysql.Frontend{}.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	verdict := nullability.Analyze(mysql.Profile{}, tree, rs[0], desc, cat, nil)
	out, err := conn.Execute(rs[0].SQL)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	defer out.Close()
	if len(out.Values) != 1 {
		t.Fatalf("rows = %d, want 1", len(out.Values))
	}
	for i, v := range out.Values[0] {
		if verdict[i] {
			t.Errorf("column %d %q is judged nullable; the builtin is total here", i, desc.Columns[i].Name)
		}
		if v.Value() == nil {
			t.Errorf("column %d %q returned NULL: a stored function shadowed the builtin", i, desc.Columns[i].Name)
		}
	}

	// Every other spelling calls the stored function, which returns NULL.
	q = compileMySQL(t, `-- name: Stored :many
-- @column a: bigint
-- @column b: bigint
-- @column c: datetime
-- @column d: bigint
SELECT count (o.id) AS a, `+"`count`(o.id) AS b, `now`() AS c, `coalesce`(o.id, 1) AS d"+` FROM orgs AS o;
`)
	rs, err = ast.Renderings(mysql.Profile{}, q)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{rs[0].SQL, "SELECT " + qual + "`coalesce`(o.id, 1) AS d, " + db + ".coalesce(o.id, 1) AS e FROM orgs AS o"}
	for _, sql := range stmts {
		desc, err := oracle.Describe(ctx, sql)
		if err != nil {
			t.Fatalf("describe %s: %v", sql, err)
		}
		tree, err := mysql.Frontend{}.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		verdict := nullability.Analyze(mysql.Profile{}, tree, ast.Rendering{SQL: sql}, desc, cat, nil)
		out, err := conn.Execute(sql)
		if err != nil {
			t.Fatalf("execute %s: %v", sql, err)
		}
		for i, v := range out.Values[0] {
			if v.Value() != nil {
				t.Errorf("%s: column %q returned %v, want the stored function's NULL", sql, desc.Columns[i].Name, v.Value())
			}
			if !verdict[i] {
				t.Errorf("SOUNDNESS VIOLATION: %s: column %q claimed non-nullable but execution returned NULL", sql, desc.Columns[i].Name)
			}
		}
		out.Close()
	}
}

// Only PostgreSQL has column lists on tables and join groups
// (dialect.RelRef.ColumnAliases).
func TestColumnListsOnTablesAreRefused(t *testing.T) {
	my, ctx := acquireMySQLWithSchema(t, mysqlNullSoundSchemaSQL)
	lite, _ := acquireSQLiteWithSchema(t, sqliteNullSoundSchemaSQL)
	for name, oracle := range map[string]dialect.Oracle{"mysql": mysql.NewOracle(my), "sqlite": sqlite.NewOracle(lite)} {
		for _, sql := range []string{
			"SELECT o.x FROM orgs AS o(x)",
			"SELECT o.x FROM members JOIN orgs AS o(x) ON 1 = 1",
			"SELECT g.x FROM (members AS m JOIN orgs AS o ON 1 = 1) AS g(x)",
		} {
			if _, err := oracle.Describe(ctx, sql); err == nil {
				t.Errorf("%s accepts %s", name, sql)
			}
		}
		if _, err := oracle.Describe(ctx, "SELECT o.id AS x FROM orgs AS o"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The order in which MySQL lists a star's columns, which column lists rename
// by position (dialect.StarMerger).
func TestMySQLStarOrder(t *testing.T) {
	conn, _ := acquireMySQLWithSchema(t, `
CREATE TABLE a (p INT, k INT, q INT, m INT);
CREATE TABLE b (r INT, k INT, s INT, m INT);
CREATE TABLE c (t INT, k INT, r INT);
CREATE TABLE e (e INT);
CREATE TABLE h (i INT, v INT INVISIBLE, z INT);
CREATE TABLE w (x INT, v INT);
`)
	for _, tc := range []struct{ from, want string }{
		// Counted: written order, a merged column first.
		{"a RIGHT JOIN b ON 1 = 1", "p k q m r k s m"},
		{"a JOIN b USING (k)", "k p q m r s m"},
		{"a LEFT JOIN b USING (m, k)", "k m p q r s"},
		{"a JOIN b USING (k) LEFT JOIN c USING (r)", "r k p q m s m t k"},
		{"a JOIN b USING (k) JOIN e ON 1 = 1 JOIN c USING (k)", "k p q m r s m e t r"},
		{"h JOIN w USING (v)", "v i z x"},
		{"e CROSS JOIN (a RIGHT JOIN b ON 1 = 1) LEFT JOIN w ON 1 = 1", "e p k q m r k s m x v"},
		// Not counted: the right side first, moved relations, and a natural
		// join that does not merge an INVISIBLE column.
		{"a RIGHT JOIN b USING (k)", "k r s m p q m"},
		{"a NATURAL RIGHT JOIN e", "e p k q m"},
		{"e RIGHT JOIN a ON 1 = 1 JOIN b USING (k)", "k p q m e r s m"},
		{"h NATURAL JOIN w", "i z x v"},
	} {
		res, err := conn.Execute("SELECT * FROM " + tc.from)
		if err != nil {
			t.Fatalf("%s: %v", tc.from, err)
		}
		var got []string
		for _, f := range res.Fields {
			got = append(got, string(f.Name))
		}
		res.Close()
		if g := strings.Join(got, " "); g != tc.want {
			t.Errorf("%s: columns %q, want %q", tc.from, g, tc.want)
		}
	}
}

func acquireMySQLWithSchema(t *testing.T, schema string) (*gomysqlclient.Conn, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		ServerVersion:    "8.4",
		SchemaSQL:        []string{schema},
	})
	if err != nil {
		t.Fatalf("acquire MySQL dev database: %v", err)
	}
	t.Cleanup(cleanup)
	return conn, ctx
}

// chooseNullCase is a template whose @choose blocks combine in a shape that
// only an interaction rendering has.
type chooseNullCase struct {
	name, src string
	null      string // returns NULL, but in no rendering before the interactions
	notNull   string // must be judged non-null
	// coupled: the blocks share a parameter, so their cases are chosen
	// together. No interaction exists, and a case rendering returns the NULL.
	coupled bool
}

// chooseRollupCases are run with each engine's spelling of ROLLUP.
func chooseRollupCases(rollup string) []chooseNullCase {
	query := func(item, where, plain, sets string) string {
		return "-- name: ChooseRollup :many\nSELECT\n@choose(v)\n@case(n)\ncount(*)\n@case(item)\n" + item + "\n@end\n AS k, count(m.email) AS c\n" +
			"FROM members AS m " + where + "\n@choose(g)\n@case(plain)\nGROUP BY " + plain + "\n@case(sets)\nGROUP BY " + sets + "\n@end\n;\n"
	}
	roll := func(expr string) string { return fmt.Sprintf(rollup, expr) }
	column := query("m.id", "", "m.id", roll("m.id"))
	return []chooseNullCase{
		{"column", column, "k", "c", false},
		{"column_with_one_parameter", strings.NewReplacer("@choose(v)", "@choose(g)", "@case(n)", "@case(plain)", "@case(item)", "@case(sets)").Replace(column), "k", "c", true},
		{"filtered_column", query("m.org_id", "WHERE m.org_id IS NOT NULL", "m.org_id", roll("m.org_id")), "k", "c", false},
		{"total_expression", query("coalesce(m.org_id, 0)", "", "m.org_id", roll("coalesce(m.org_id, 0)")), "k", "c", false},
		{"count_in_every_case", query("count(m.org_id)", "", "m.id", roll("m.id")), "", "k", false},
		{"no_grouping_sets", query("m.id", "", "m.id", "m.id, m.email"), "", "k", false},
	}
}

// runChooseNullCases judges each template twice, then executes every shape:
// without the interaction renderings, so that the verdict cannot rest on one
// that has the combination, and with all of them, as the pipeline does. query
// returns, per row, which columns are NULL.
func runChooseNullCases(t *testing.T, p dialect.LexerProfile, fe dialect.Frontend, o dialect.Oracle, cases []chooseNullCase,
	compile func(*testing.T, string) *template.QueryTemplate, query func(t *testing.T, sql string) [][]bool) {

	t.Helper()
	ctx := context.Background()
	cat, err := o.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := compile(t, tc.src)
			rs, err := ast.Renderings(p, q)
			if err != nil {
				t.Fatal(err)
			}
			base := slices.IndexFunc(rs, func(r ast.Rendering) bool { return r.Kind == ast.RenderInteraction })
			if tc.coupled != (base < 0) {
				t.Fatalf("interaction renderings: %v, want %v; the case proves nothing", base >= 0, !tc.coupled)
			}
			if base < 0 {
				base = len(rs)
			}
			single := map[string]bool{}
			descs := make([]dialect.Desc, len(rs))
			for i, r := range rs {
				if i < base {
					single[r.SQL] = true
				}
				if descs[i], err = o.Describe(ctx, r.SQL); err != nil {
					t.Fatalf("describe: %v", err)
				}
			}
			if d := rules.CheckTypeAgreement(q, rs, descs); len(d) != 0 {
				t.Fatalf("the pipeline rejects the template: %+v", d)
			}
			verdicts := map[string][]bool{}
			for name, n := range map[string]int{"without the interactions": base, "with all renderings": len(rs)} {
				if verdicts[name], err = nullability.AnalyzeAll(p, fe, rs[:n], descs[:n], cat, nil); err != nil {
					t.Fatal(err)
				}
			}
			sawNull := make([]bool, len(descs[0].Columns))
			keys, _ := shape.Enumerate(q, 0)
			for _, k := range keys {
				r, err := ast.RenderShape(p, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range query(t, r.SQL) {
					for i, null := range row {
						if !null {
							continue
						}
						sawNull[i] = true
						if !tc.coupled && single[r.SQL] && descs[0].Columns[i].Name == tc.null {
							t.Errorf("a rendering before the interactions returns NULL, too: %s", r.SQL)
						}
						for name, verdict := range verdicts {
							if !verdict[i] {
								t.Errorf("SOUNDNESS VIOLATION: column %d %q claimed non-nullable (%s) but shape %s returned NULL:\n%s", i, descs[0].Columns[i].Name, name, k, r.SQL)
							}
						}
					}
				}
			}
			requireNull(t, tc.null, descs[0], sawNull)
			for i, c := range descs[0].Columns {
				for name, verdict := range verdicts {
					if c.Name == tc.notNull && verdict[i] {
						t.Errorf("column %q is judged nullable (%s)", c.Name, name)
					}
				}
			}
		})
	}
}

// One block selects a column, another groups with ROLLUP: every rendering before
// the interactions has the first case of one of them, so none shows the column's
// NULL. (SQLite has no grouping sets.)
func TestNullabilitySoundness_ChooseBlocksCombine(t *testing.T) {
	conn, ctx := acquireWithSchema(t, nullSoundSchemaSQL)
	if _, err := conn.Exec(ctx, nullSoundSeedSQL); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cases := chooseRollupCases("ROLLUP (%s)")
	with := func(src, sets string) string { return strings.ReplaceAll(src, "ROLLUP (m.id)", sets) }
	// The grand total of no rows is a row.
	strict := strings.NewReplacer("m.id\n@end", "max(m.id)\n@end", "members AS m", "members AS m WHERE m.id = 99").Replace(cases[0].src)
	listed := func(src string) string { return strings.ReplaceAll(src, "members AS m", "members AS m(k)") }
	strictListed := listed(strings.NewReplacer("count(*)", "'x'", "max(m.id)", "max(m.email)", "m.id", "m.k").Replace(strict))
	cases = append(cases,
		chooseNullCase{"filter_beyond_a_column_list", listed(cases[2].src), "k", "c", false},
		chooseNullCase{"strict_aggregate_beyond_a_column_list", strictListed, "k", "c", false},
		chooseNullCase{"strict_aggregate_beyond_a_column_list_without_grouping_sets", strings.ReplaceAll(strictListed, "ROLLUP (m.k)", "m.k, m.email"), "", "k", false},
		chooseNullCase{"cube", with(cases[0].src, "CUBE (m.id)"), "k", "c", false},
		chooseNullCase{"grouping_sets", with(cases[0].src, "GROUPING SETS ((m.id), ())"), "k", "c", false},
		chooseNullCase{"strict_aggregate", strict, "k", "c", false},
		chooseNullCase{"strict_aggregate_empty_grouping_set", with(strict, "()"), "k", "c", false})
	runChooseNullCases(t, postgres.Profile{}, postgres.Frontend{}, postgres.NewOracle(conn), cases, compile, func(t *testing.T, sql string) [][]bool {
		rows, err := conn.Query(ctx, sql)
		if err != nil {
			t.Fatalf("execute: %v\n%s", err, sql)
		}
		nulls, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([]bool, error) {
			vals, err := r.Values()
			null := make([]bool, len(vals))
			for i, v := range vals {
				null[i] = v == nil
			}
			return null, err
		})
		if err != nil {
			t.Fatalf("execute: %v\n%s", err, sql)
		}
		return nulls
	})
}

func TestMySQLNullabilitySoundness_ChooseBlocksCombine(t *testing.T) {
	conn, _ := acquireMySQLWithSchema(t, mysqlNullSoundSchemaSQL)
	if _, err := conn.Execute("INSERT INTO members VALUES (1, 'a@example.com', 1), (2, 'b@example.com', NULL)"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	runChooseNullCases(t, mysql.Profile{}, mysql.Frontend{}, mysql.NewOracle(conn), chooseRollupCases("%s WITH ROLLUP"), compileMySQL, func(t *testing.T, sql string) [][]bool {
		res, err := conn.Execute(sql)
		if err != nil {
			t.Fatalf("execute: %v\n%s", err, sql)
		}
		defer res.Close()
		nulls := make([][]bool, len(res.Values))
		for i, row := range res.Values {
			for _, v := range row {
				nulls[i] = append(nulls[i], v.Value() == nil)
			}
		}
		return nulls
	})
}

// ---- SQLite ----------------------------------------------------------------

const sqliteNullSoundSchemaSQL = `
CREATE TABLE orgs (
    id   INTEGER PRIMARY KEY,
    name TEXT NOT NULL
);
CREATE TABLE members (
    id     INTEGER PRIMARY KEY,
    email  TEXT NOT NULL,
    org_id INTEGER
);
CREATE VIEW members_orgs AS
  SELECT m.id AS member_id, m.email, o.name AS org_name
  FROM members AS m LEFT JOIN orgs AS o ON o.id = m.org_id;
-- upd_members is dedicated to the UPDATE … RETURNING case (H1): its
-- UPDATE mutates org_id, so no other case may read it.
CREATE TABLE upd_members (
    id     INTEGER PRIMARY KEY,
    org_id INTEGER
);
-- tags carries a BLOB NOT NULL column read by a scalar-subquery
-- projection (audit-19): SQLite attributes the sublink column through to
-- tags.label, but the subquery returns NULL on zero matches.
CREATE TABLE tags (
    id     INTEGER PRIMARY KEY,
    doc_id INTEGER,
    label  BLOB NOT NULL
);
CREATE TABLE ledger (
    account INTEGER NOT NULL,
    r       REAL NOT NULL,
    i       INTEGER NOT NULL,
    s       TEXT NOT NULL
);
-- ret_orgs is dedicated to the INSERT and DELETE … RETURNING cases.
CREATE TABLE ret_orgs (
    id   INTEGER PRIMARY KEY,
    name TEXT NOT NULL
);
CREATE TABLE gens (id INTEGER PRIMARY KEY, org_id INTEGER GENERATED ALWAYS AS (id + 100));
`

var sqliteNullSoundCases = []struct {
	name string
	src  string
	note string
	null string // a column that must come back NULL, or the case proves nothing
	// notNull is a column that must be judged non-nullable.
	notNull string
}{
	{
		name: "control_plain_left_join",
		src: `-- name: ControlLeftJoin :many
SELECT m.email, o.name AS org_name
FROM members AS m LEFT JOIN orgs AS o ON o.id = m.org_id
ORDER BY m.id;
`,
		note: "sanity: direct LEFT JOIN handling",
	},
	{
		name: "scalar_subquery_projection_blob",
		src: `-- name: SiblingLabel :many
SELECT t.label AS own_label,
       (SELECT s.label FROM tags AS s
        WHERE s.doc_id = t.doc_id AND s.id <> t.id
        ORDER BY s.id LIMIT 1) AS sibling_label
FROM tags AS t
ORDER BY t.id;
`,
		note: "SQLite attributes the scalar-subquery column sibling_label through the sublink to tags.label (BLOB NOT NULL), and tags is also present non-null-extended in the outer FROM — but the subquery yields NULL on zero matches, so sibling_label must stay nullable (audit-19). own_label is a real column reference and stays non-null.",
	},
	{
		name: "sublink_in_derived_table_body",
		src: `-- name: SublinkInDerived :many
SELECT d.sl FROM (
  SELECT (SELECT s.label FROM tags AS s WHERE s.id = t.id + 999) AS sl
  FROM tags AS t
) AS d
ORDER BY d.sl;
`,
		note: "the scalar subquery lives in a DERIVED-TABLE body's projection; SQLite resolves d.sl through the derived table and the sublink to tags.label (BLOB), and tags is present via the body's own FROM — the top-level TargetItem.Sublink guard never reaches it, so d.sl must stay nullable (audit-20). The subquery matches zero rows → NULL.",
	},
	{
		name: "sublink_in_cte_body",
		src: `-- name: SublinkInCTE :many
WITH c AS (
  SELECT (SELECT s.label FROM tags AS s WHERE s.id = t.id + 999) AS sl
  FROM tags AS t
)
SELECT c.sl FROM c ORDER BY c.sl;
`,
		note: "same as sublink_in_derived_table_body but through a CTE body (audit-20).",
	},
	{
		name: "sublink_in_derived_values_body",
		src: `-- name: SublinkInDerivedValues :many
SELECT o.name, d.column1 AS parent FROM orgs AS o CROSS JOIN (VALUES ((SELECT p.name FROM orgs AS p WHERE p.id = 99))) AS d;
`,
		note: "the column of a VALUES body is attributed through the subquery to orgs.name, and the outer orgs is a clean instance of it",
		null: "parent",
	},
	{
		name: "sublink_in_any_row_of_a_values_body",
		src: `-- name: SublinkInValuesRows :many
SELECT o.name, d.column1 AS parent FROM orgs AS o CROSS JOIN (VALUES ((SELECT p.name FROM orgs AS p WHERE p.id = 99)), ((SELECT p.name FROM orgs AS p WHERE p.id = 1))) AS d;
`,
		note: "as above with several rows, of which only the first has no value",
		null: "parent",
	},
	{
		name: "sublink_in_cte_values_body",
		src: `-- name: SublinkInCTEValues :many
WITH d(pad, parent) AS (VALUES (1, (SELECT p.name FROM orgs AS p WHERE p.id = 99)))
SELECT o.name, d.parent FROM orgs AS o CROSS JOIN d;
`,
		note: "as above through a CTE, in the second column",
		null: "parent",
	},
	{
		name: "values_body_without_sublink",
		src: `-- name: PlainValues :many
SELECT o.name, d.column1 AS pad FROM orgs AS o CROSS JOIN (VALUES (NULL)) AS d;
`,
		note:    "positive: a VALUES body without a subquery takes nothing from orgs.name",
		null:    "pad",
		notNull: "name",
	},
	{
		name: "star_plus_sublink_projection",
		src: `-- name: StarPlusSublink :many
SELECT t.*,
       (SELECT s.label FROM tags AS s WHERE s.id = t.id + 999) AS sl
FROM tags AS t
ORDER BY t.id;
`,
		note: "a `*` de-aligns the projection so the per-column Sublink flag is unavailable; the sublink column sl is still attributed through to tags.label (BLOB) and must not narrow (audit-21). The subquery matches zero rows → NULL.",
	},
	{
		name: "sublink_in_update_returning",
		src: `-- name: SublinkInUpdateReturning :many
UPDATE upd_members SET org_id = 5 WHERE id = 1 RETURNING id, (SELECT m.id FROM upd_members AS m WHERE m.id = 99) AS x;
`,
		note:    "RETURNING attributes the subquery to upd_members.id, the target's own NOT NULL column",
		null:    "x",
		notNull: "id",
	},
	{
		name: "sublink_in_update_from_returning",
		src: `-- name: SublinkInUpdateFromReturning :many
UPDATE upd_members SET org_id = 5 FROM orgs AS o WHERE o.id = upd_members.id RETURNING ((SELECT p.name FROM orgs AS p WHERE p.id = 99)) AS x;
`,
		note: "as above with the table of a FROM source",
		null: "x",
	},
	{
		name: "sublink_beside_a_star_in_returning",
		src: `-- name: SublinkBesideAStarInReturning :many
UPDATE upd_members SET org_id = 5 WHERE id = 1 RETURNING *, (SELECT m.id FROM upd_members AS m WHERE m.id = 99) AS x;
`,
		note: "the star hides the position of the subquery",
		null: "x",
	},
	{
		name: "sublink_in_insert_returning",
		src: `-- name: SublinkInInsertReturning :many
INSERT INTO ret_orgs (id, name) VALUES (2, 'b') RETURNING name, (SELECT p.name FROM ret_orgs AS p WHERE p.id = 99) AS x;
`,
		note:    "as above for INSERT",
		null:    "x",
		notNull: "name",
	},
	{
		name: "sublink_in_delete_returning",
		src: `-- name: SublinkInDeleteReturning :many
DELETE FROM ret_orgs WHERE id = 1 RETURNING name, (SELECT p.name FROM ret_orgs AS p WHERE p.id = 99) AS x;
`,
		note:    "as above for DELETE",
		null:    "x",
		notNull: "name",
	},
	{
		name: "view_with_internal_left_join",
		src: `-- name: ViaView :many
SELECT v.member_id, v.email, v.org_name
FROM members_orgs AS v
ORDER BY v.member_id;
`,
		note: "column-origin attribution resolves through views",
	},
	{
		name: "view_with_direct_instance",
		src: `-- name: ViewPlusDirect :many
SELECT v.org_name, o2.name AS direct_name
FROM members_orgs AS v JOIN orgs AS o2 ON 1 = 1
ORDER BY v.member_id, o2.id;
`,
		note: "view-piercing: v.org_name is attributed to base orgs.name, and the DIRECT orgs o2 instance must NOT vouch for it (the view's internal LEFT JOIN nulls it)",
	},
	{
		name: "view_in_derived_with_direct_instance",
		src: `-- name: ViewInDerivedPlusDirect :many
SELECT s.org_name, o2.name AS direct_name
FROM (SELECT vv.org_name, vv.member_id FROM members_orgs AS vv) AS s
JOIN orgs AS o2 ON 1 = 1
ORDER BY s.member_id, o2.id;
`,
		note: "view piercing survives a flattening derived table: attribution still reaches base orgs.name",
	},
	{
		name: "view_on_null_side_with_direct_instance",
		src: `-- name: ViewOuterPlusDirect :many
SELECT o2.name AS direct_name, v.org_name
FROM orgs AS o2 LEFT JOIN members_orgs AS v ON 1 = 1
ORDER BY o2.id, v.member_id;
`,
		note: "view on the null-extended side: the hazard lands on the view OID, but attribution is base orgs.name — the clean o2 must not vouch",
	},
	{
		name: "derived_table_on_null_side",
		src: `-- name: ViaDerived :many
SELECT m.email, s.name AS org_name
FROM members AS m LEFT JOIN (SELECT o.id, o.name FROM orgs AS o) AS s ON s.id = m.org_id
ORDER BY m.id;
`,
		note: "flattened-subquery origin attribution",
	},
	{
		name: "cte_on_null_side",
		src: `-- name: ViaCTE :many
WITH s AS (SELECT o.id, o.name FROM orgs AS o)
SELECT m.email, s.name AS org_name
FROM members AS m LEFT JOIN s ON s.id = m.org_id
ORDER BY m.id;
`,
		note: "CTE origin attribution",
	},
	{
		name: "total_expression_in_first_union_branch",
		src: `-- name: UnionTotalFirst :many
SELECT count(*) AS v, 1 AS w FROM members AS m
UNION ALL
SELECT m2.org_id AS v, m2.org_id AS w FROM members AS m2;
`,
		note: "the first branch's total expressions say nothing about the other branch's rows",
	},
	{
		name: "union_all_branch_provenance",
		src: `-- name: UnionBranches :many
SELECT m.id AS v FROM members AS m
UNION ALL
SELECT m2.org_id AS v FROM members AS m2;
`,
		note: "compound-select output attribution",
	},
	// ---- recursive provenance (design 05 §2b) ----
	{
		name: "derived_inner_join_narrows",
		src: `-- name: DerivedInner :many
SELECT m.email, s.name AS org_name
FROM members AS m JOIN (SELECT o.id, o.name FROM orgs AS o) AS s ON s.id = m.org_id
ORDER BY m.id;
`,
		note: "positive: recursion narrows a clean INNER-joined derived table — execution must agree",
	},
	{
		name: "derived_body_left_join",
		src: `-- name: DerivedBodyLeft :many
SELECT s.org_name FROM members AS m
JOIN (SELECT m2.id, o.name AS org_name
      FROM members AS m2 LEFT JOIN orgs AS o ON o.id = m2.org_id) AS s
  ON s.id = m.id
ORDER BY m.id;
`,
		note: "null extension INSIDE the derived body must survive the recursion",
	},
	{
		name: "union_in_derived_with_direct_instance",
		src: `-- name: UnionInDerived :many
SELECT o1.name AS n1, s.v FROM orgs AS o1
JOIN (SELECT o.id AS v FROM orgs AS o UNION ALL SELECT m.org_id FROM members AS m) AS s ON 1
ORDER BY o1.id, s.v NULLS LAST;
`,
		note: "SQLite attributes compound output to the FIRST branch — poisoning must cover it even one level down",
	},
	{
		name: "recursive_cte",
		src: `-- name: RecCTE :many
WITH RECURSIVE r AS (
  SELECT m.id, m.org_id FROM members AS m
  UNION ALL
  SELECT r.id + 100, r.org_id FROM r WHERE r.id < 100
)
SELECT r.org_id FROM r ORDER BY r.org_id NULLS LAST;
`,
		note: "recursive CTE output must stay conservative",
	},
	{
		name: "cte_inner_join_narrows",
		src: `-- name: CTEInner :many
WITH s AS (SELECT o.id, o.name FROM orgs AS o)
SELECT m.email, s.name AS org_name
FROM members AS m JOIN s ON s.id = m.org_id
ORDER BY m.id;
`,
		note: "positive: recursion narrows a clean INNER-joined CTE — execution must agree",
	},
	// ---- a hazardous body reading a CTE (design 05 §2b) ----
	{
		name: "sublink_reads_cte",
		src: `-- name: SublinkReadsCTE :many
WITH c AS (SELECT t.id, t.label FROM tags AS t),
     d AS (SELECT (SELECT c.label FROM c WHERE c.id = m.id + 999) AS sl FROM members AS m)
SELECT d.sl FROM d JOIN tags AS z ON 1 = 1;
`,
		note: "SQLite attributes d.sl through the sublink and c to tags.label; poisoning must reach tags behind the CTE name",
		null: "sl",
	},
	{
		name: "sublink_reads_chained_ctes",
		src: `-- name: SublinkReadsChainedCTEs :many
WITH a AS (SELECT t.id, t.label FROM tags AS t),
     b AS (SELECT a.id, a.label FROM a),
     c AS (SELECT b.id, b.label FROM b),
     d AS (SELECT (SELECT c.label FROM c WHERE c.id = m.id + 999) AS sl FROM members AS m)
SELECT d.sl FROM d JOIN tags AS z ON 1 = 1;
`,
		note: "the base table is several CTE names away",
		null: "sl",
	},
	{
		name: "sublink_reads_shadowing_cte",
		src: `-- name: SublinkReadsShadowingCTE :many
WITH orgs AS (SELECT t.id, t.label FROM tags AS t),
     d AS (SELECT (SELECT c.label FROM orgs AS c WHERE c.id = m.id + 999) AS sl FROM members AS m)
SELECT d.sl FROM d JOIN tags AS z ON 1 = 1;
`,
		note: "orgs is the CTE over tags, not the base table orgs",
		null: "sl",
	},
	{
		name: "sublink_reads_later_cte",
		src: `-- name: SublinkReadsLaterCTE :many
WITH d AS (SELECT (SELECT c.label FROM c WHERE c.id = m.id + 999) AS sl FROM members AS m),
     c AS (SELECT t.id, t.label FROM tags AS t)
SELECT d.sl FROM d JOIN tags AS z ON 1 = 1;
`,
		note: "SQLite makes a whole WITH list visible in every body",
		null: "sl",
	},
	// ---- a clean body reading a later CTE (design 05 §2b) ----
	{
		name: "later_cte_null_extended",
		src: `-- name: LaterCTENullExtended :many
WITH a AS (SELECT c.label FROM members AS m LEFT JOIN c ON c.id = m.id + 999),
     c AS (SELECT t.id, t.label FROM tags AS t)
SELECT a.label FROM a JOIN tags AS z ON 1 = 1;
`,
		note: "c is the later CTE, so the LEFT JOIN null-extends tags behind it",
		null: "label",
	},
	{
		name: "later_cte_hazardous",
		src: `-- name: LaterCTEHazardous :many
WITH a AS (SELECT c.label FROM c),
     c AS (SELECT (SELECT t.label FROM tags AS t WHERE t.id = 999) AS label FROM members AS m)
SELECT a.label FROM a JOIN tags AS z ON 1 = 1;
`,
		note: "the hazardous body is reachable only through the later name",
		null: "label",
	},
	{
		name: "later_cte_second_instance_is_not_null",
		src: `-- name: LaterCTESecondInstance :many
WITH a AS (SELECT c.label FROM members AS m JOIN c ON 1 = 1),
     c AS (SELECT t.label FROM members AS m LEFT JOIN tags AS t ON t.id = 999)
SELECT a.label FROM a JOIN tags AS z ON 1 = 1 WHERE z.label IS NOT NULL;
`,
		note: "IS NOT NULL on z must not vouch for the instance of tags behind the later CTE",
		null: "label",
	},
	// ---- UPDATE … RETURNING skeleton IS NOT NULL (H1) ----
	{
		name: "update_returning_is_not_null",
		src: `-- name: UpdReturn :many
UPDATE upd_members SET org_id = NULL WHERE org_id IS NOT NULL RETURNING org_id;
`,
		note: "the WHERE tests the OLD row, RETURNING yields the NEW (NULL) row, so a skeleton `org_id IS NOT NULL` must NOT narrow the returned org_id (UPDATE is exempt, design 05 §3a.3)",
	},
	{
		name: "implicit_aggregate",
		src: `-- name: ImplicitAggregate :many
SELECT m.email, count(*) AS k FROM members AS m WHERE m.id > 99;
`,
		note:    "no row matches, yet an aggregate without GROUP BY returns one",
		null:    "email",
		notNull: "k",
	},
	{
		name: "implicit_aggregate_is_not_null",
		src: `-- name: ImplicitAggregateFiltered :many
SELECT m.org_id, max(m.id) + 1 AS k FROM members AS m WHERE m.org_id IS NOT NULL AND m.id > 99;
`,
		note: "the filter says nothing about a row that comes from no input row",
		null: "org_id",
	},
	{
		name: "implicit_aggregate_star",
		src: `-- name: ImplicitAggregateStar :many
SELECT m.*, count(*) AS k FROM members AS m WHERE m.id > 99;
`,
		note: "a star is a list of bare columns",
		null: "email",
	},
	{
		name: "implicit_aggregate_in_window",
		src: `-- name: ImplicitAggregateWindow :many
SELECT m.email, row_number() OVER (ORDER BY count(*)) AS k FROM members AS m WHERE m.id > 99;
`,
		note: "the aggregate stands only in a window definition",
		null: "email",
	},
	{
		name: "implicit_aggregate_derived_table",
		src: `-- name: ImplicitAggregateDerived :many
SELECT d.email FROM (SELECT m.email, count(*) AS k FROM members AS m WHERE m.id > 99) AS d JOIN members AS z ON 1 = 1;
`,
		note: "a clean instance of members must not vouch for the one in the body",
		null: "email",
	},
	{
		name: "implicit_aggregate_cte",
		src: `-- name: ImplicitAggregateCTE :many
WITH d AS (SELECT m.email, count(*) AS k FROM members AS m WHERE m.id > 99) SELECT d.email FROM d;
`,
		note: "the same in a CTE",
		null: "email",
	},
	{
		name: "implicit_aggregate_in_subquery",
		src: `-- name: ImplicitAggregateSubquery :many
SELECT m.email, (SELECT count(m.id) FROM orgs AS o) AS k FROM members AS m WHERE m.id > 99;
`,
		note: "count(m.id) reads only outer columns, so it is an aggregate of the outer query",
		null: "email",
	},
	{
		name: "implicit_aggregate_two_subqueries_down",
		src: `-- name: ImplicitAggregateDeep :many
SELECT m.email, (SELECT (SELECT max(m.id) FROM orgs AS p) FROM orgs AS o) AS k FROM members AS m WHERE m.id > 99;
`,
		note: "it belongs to the outer query from any depth",
		null: "email",
	},
	{
		name: "implicit_aggregate_beside_a_local_subquery",
		src: `-- name: ImplicitAggregateArgument :many
SELECT m.email, (SELECT count((SELECT o.id FROM orgs AS o LIMIT 1) + m.id) FROM orgs AS p) AS k FROM members AS m WHERE m.id > 99;
`,
		note: "a column of a subquery in the argument does not bind the aggregate",
		null: "email",
	},
	{
		name: "implicit_aggregate_shadowed_table",
		src: `-- name: ImplicitAggregateShadowed :many
WITH orgs AS (SELECT 1 AS q) SELECT m.id, (SELECT max(email) FROM orgs) AS k FROM members AS m WHERE m.id > 99;
`,
		note: "the CTE has no column email, so the name is the outer one",
		null: "id",
	},
	{
		name: "subquery_aggregates_its_own_columns",
		src: `-- name: SubqueryAggregate :many
SELECT m.org_id, m.email, (SELECT max(name) FROM orgs) AS k FROM members AS m;
`,
		note:    "positive: max(name) belongs to the subquery",
		null:    "org_id",
		notNull: "email",
	},
	{
		name: "derived_table_of_aggregates",
		src: `-- name: DerivedAggregates :many
SELECT m.org_id, m.email, d.k FROM members AS m JOIN (SELECT count(*) AS k FROM members AS z WHERE z.id > 99) AS d ON 1 = 1;
`,
		note:    "positive: the body exposes no column of members",
		null:    "org_id",
		notNull: "email",
	},
	{
		name: "subquery_aggregates_a_star_column",
		src: `-- name: SubqueryAggregateStar :many
WITH c AS (SELECT * FROM orgs) SELECT m.org_id, m.email, (SELECT max(c.name) FROM c) AS k FROM members AS m;
`,
		note:    "positive: only the subquery has a relation c",
		null:    "org_id",
		notNull: "email",
	},
	{
		name: "subquery_aggregates_a_table_function",
		src: `-- name: SubqueryAggregateFunction :many
SELECT m.org_id, m.email, (SELECT group_concat(j.value) FROM json_each('[1,2]') AS j WHERE j.value <> m.id) AS k FROM members AS m;
`,
		note:    "positive: only the subquery has a relation j",
		null:    "org_id",
		notNull: "email",
	},
	{
		name: "implicit_aggregate_in_like_escape",
		src: `-- name: ImplicitAggregateEscape :many
SELECT m.email, coalesce('a' LIKE 'b' ESCAPE max(m.email), 0) AS k FROM members AS m WHERE m.id > 99;
`,
		note: "the ESCAPE operand is an expression, too",
		null: "email",
	},
	{
		name: "implicit_aggregate_join_alias",
		src: `-- name: ImplicitAggregateJoinAlias :many
SELECT q.email, (SELECT count(q.org_id) FROM json_each('[1]') AS q) AS k FROM (members JOIN orgs ON 1 = 0) AS q;
`,
		note: "json_each has no org_id, so q is the alias of the outer join",
		null: "email",
	},
	{
		name: "implicit_aggregate_parenthesized_table",
		src: `-- name: ImplicitAggregateParenthesizedTable :many
SELECT members.email, (SELECT count(members.id) FROM (members) AS q) AS k FROM members WHERE members.id > 99;
`,
		note: "(members) AS q hides the name members, so the column is the outer one",
		null: "email",
	},
	{
		name: "implicit_aggregate_unnamed_table_function",
		src: `-- name: ImplicitAggregateUnnamedTableFunction :many
SELECT m.email, (SELECT count(json_each.value) FROM (SELECT * FROM orgs) AS json_each) AS k FROM members AS m, json_each('[]');
`,
		note: "a table function without an alias goes by its own name",
		null: "email",
	},
	{
		name: "grouped_by_a_constant",
		src: `-- name: GroupedByConstant :many
SELECT m.org_id, m.email, count(*) AS k FROM members AS m GROUP BY m.id + 0;
`,
		note:    "positive: any GROUP BY gives no row without input",
		null:    "org_id",
		notNull: "email",
	},
	// ---- a bare IS NOT NULL on a merged column (design 05 §3a) ----
	{
		name: "bare_filter_merged_with_derived",
		src: `-- name: BareFilterDerived :many
SELECT o.id, id AS merged FROM (SELECT m.id FROM members AS m) AS d LEFT JOIN orgs AS o USING (id) WHERE id IS NOT NULL;
`,
		note: "the bare id is d.id, not the null-extended o.id",
		null: "id",
	},
	{
		name: "bare_filter_merged_with_cte_natural",
		src: `-- name: BareFilterNatural :many
WITH d AS (SELECT m.id FROM members AS m) SELECT o.id FROM d NATURAL LEFT JOIN orgs AS o WHERE id IS NOT NULL;
`,
		note: "NATURAL merges id too",
		null: "id",
	},
	{
		name: "bare_filter_merged_in_a_chain",
		src: `-- name: BareFilterChain :many
SELECT o.id FROM (SELECT m.id FROM members AS m) AS d LEFT JOIN (SELECT 1 AS id) AS e USING (id) LEFT JOIN orgs AS o USING (id) WHERE id IS NOT NULL;
`,
		note: "two joins merge id; its value is the leftmost one",
		null: "id",
	},
	{
		name: "bare_filter_merged_on_preserved_side",
		src: `-- name: BareFilterPreserved :many
SELECT m.org_id, d.x FROM members AS m LEFT JOIN (SELECT o.id AS org_id, NULLIF(1, 1) AS x FROM orgs AS o) AS d USING (org_id) WHERE org_id IS NOT NULL;
`,
		note:    "positive: members is the preserved side, so the bare org_id is m.org_id",
		null:    "x",
		notNull: "org_id",
	},
	{
		name: "bare_filter_merged_by_inner_join",
		src: `-- name: BareFilterInner :many
SELECT m.org_id, d.x FROM (SELECT o.id AS org_id, NULLIF(1, 1) AS x FROM orgs AS o) AS d JOIN members AS m USING (org_id) WHERE org_id IS NOT NULL;
`,
		note:    "positive: an inner join makes both columns equal",
		null:    "x",
		notNull: "org_id",
	},
	{
		name: "bare_filter_of_an_unmerged_column",
		src: `-- name: BareFilterUnmerged :many
SELECT o.name, d.x FROM (SELECT m.id, NULLIF(1, 1) AS x FROM members AS m) AS d LEFT JOIN orgs AS o USING (id) WHERE name IS NOT NULL;
`,
		note:    "positive: no join merges name, so it is o.name",
		null:    "x",
		notNull: "name",
	},
	{
		name: "bare_filter_merged_with_generated_column",
		src: `-- name: BareFilterGenerated :many
SELECT m.org_id FROM gens AS g LEFT JOIN members AS m USING (org_id) WHERE org_id IS NOT NULL;
`,
		note: "PRAGMA table_info does not list the generated column, so the catalog shows org_id only in members",
		null: "org_id",
	},
	{
		name: "qualified_filter_merged_under_a_shared_alias",
		src: `-- name: SharedAliasUsing :many
SELECT o._rowid_ AS rid FROM (SELECT m.id FROM members AS m) AS o LEFT JOIN orgs AS o USING (id) WHERE o.id IS NOT NULL;
`,
		note: "both items are named o, so the merged o.id is the first one's",
		null: "rid",
	},
	{
		name: "qualified_filter_merged_under_a_shared_cte_name",
		src: `-- name: SharedAliasNatural :many
WITH o AS (SELECT m.id FROM members AS m) SELECT o.oid AS rid, o.name FROM o NATURAL LEFT JOIN orgs AS o WHERE o.id IS NOT NULL;
`,
		note: "the CTE o comes first, so o.id is its column",
		null: "rid",
	},
	{
		name: "qualified_filter_merged_under_a_join_group_alias",
		src: `-- name: GroupAliasUsing :many
SELECT o._rowid_ AS rid FROM ((SELECT m.id FROM members AS m) AS d CROSS JOIN (SELECT 1 AS k) AS e) AS o LEFT JOIN orgs AS o USING (id) WHERE o.id IS NOT NULL;
`,
		note: "the first o is the join group",
		null: "rid",
	},
	{
		name: "aggregate_of_a_merged_column_under_a_shared_alias",
		src: `-- name: SharedAliasAggregate :many
SELECT max(g.id) AS m FROM orgs AS o LEFT JOIN (SELECT 99 AS id) AS g USING (id) JOIN members AS g USING (id) GROUP BY o.id;
`,
		note: "g.id is the null-extended first item's, not members.id",
		null: "m",
	},
	{
		name: "aggregate_of_a_merged_column_of_the_first_item",
		src: `-- name: SharedAliasAggregateFirst :many
SELECT max(g.id) AS m, g.x FROM members AS g LEFT JOIN (SELECT 99 AS id, 1 AS x) AS g USING (id) GROUP BY g.id;
`,
		note:    "positive: members is the first g, and preserved",
		null:    "x",
		notNull: "m",
	},
	{
		name: "derived_table_named_like_a_hidden_relation",
		src: `-- name: HiddenDerived :many
SELECT g.id FROM (SELECT 1 AS k) AS e LEFT JOIN (orgs AS j) AS g ON g.id = 99 CROSS JOIN (SELECT m.id FROM members AS m) AS j WHERE j.id IS NOT NULL;
`,
		note: "j is the derived table: the alias g hides orgs AS j",
		null: "id",
	},
	{
		name: "sum_of_infinities_real",
		src: `-- name: SumInfReal :many
-- @column x: real
SELECT sum(l.r) AS x, l.account FROM ledger AS l GROUP BY l.account;
`,
		note:    "the sum of +Inf and -Inf is NaN, which SQLite returns as NULL, and the column can hold both",
		null:    "x",
		notNull: "account",
	},
	{
		name: "avg_of_infinities_real",
		src: `-- name: AvgInfReal :many
-- @column x: real
SELECT avg(l.r) AS x, l.account FROM ledger AS l GROUP BY l.account;
`,
		note:    "the sum of +Inf and -Inf is NaN, which SQLite returns as NULL, and the column can hold both",
		null:    "x",
		notNull: "account",
	},
	{
		name: "sum_of_infinities_integer",
		src: `-- name: SumInfInteger :many
-- @column x: real
SELECT sum(l.i) AS x, l.account FROM ledger AS l GROUP BY l.account;
`,
		note:    "the sum of +Inf and -Inf is NaN, which SQLite returns as NULL, and the column can hold both",
		null:    "x",
		notNull: "account",
	},
	{
		name: "avg_of_infinities_integer",
		src: `-- name: AvgInfInteger :many
-- @column x: real
SELECT avg(l.i) AS x, l.account FROM ledger AS l GROUP BY l.account;
`,
		note:    "the sum of +Inf and -Inf is NaN, which SQLite returns as NULL, and the column can hold both",
		null:    "x",
		notNull: "account",
	},
	{
		name: "sum_of_infinities_text",
		src: `-- name: SumInfText :many
-- @column x: real
SELECT sum(l.s) AS x, l.account FROM ledger AS l GROUP BY l.account;
`,
		note:    "the sum of +Inf and -Inf is NaN, which SQLite returns as NULL, and the column can hold both",
		null:    "x",
		notNull: "account",
	},
	{
		name: "avg_of_infinities_text",
		src: `-- name: AvgInfText :many
-- @column x: real
SELECT avg(l.s) AS x, l.account FROM ledger AS l GROUP BY l.account;
`,
		note:    "the sum of +Inf and -Inf is NaN, which SQLite returns as NULL, and the column can hold both",
		null:    "x",
		notNull: "account",
	},
	{
		name: "max_of_infinities",
		src: `-- name: MaxInf :many
-- @column x: real
SELECT max(l.r) AS x, NULLIF(1, 1) AS n FROM ledger AS l GROUP BY l.account;
`,
		note:    "positive: max returns one of its input values",
		null:    "n",
		notNull: "x",
	},
}

func TestSQLiteNullabilitySoundnessAdversarial(t *testing.T) {
	conn, ctx := acquireSQLiteWithSchema(t, sqliteNullSoundSchemaSQL)
	oracle := sqlite.NewOracle(conn)
	if err := conn.Exec(`
INSERT INTO orgs VALUES (1, 'acme');
INSERT INTO members VALUES (1, 'a@example.com', 1), (2, 'b@example.com', NULL);
INSERT INTO upd_members VALUES (1, 5);
INSERT INTO ret_orgs VALUES (1, 'a');
-- 9e999 is infinity; an INTEGER column stores it, too.
INSERT INTO ledger VALUES (1, 9e999, 9e999, '9e999'), (1, -9e999, -9e999, '-9e999');
INSERT INTO gens (id) VALUES (1);
-- one tag whose doc has no sibling: the sibling scalar subquery matches
-- zero rows and yields NULL for its BLOB column.
INSERT INTO tags VALUES (1, 100, x'aa');
`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range sqliteNullSoundCases {
		t.Run(tc.name, func(t *testing.T) {
			q := compileSQLite(t, tc.src)
			rs, err := ast.Renderings(sqlite.Profile{}, q)
			if err != nil {
				t.Fatal(err)
			}
			desc, err := oracle.Describe(ctx, rs[0].SQL)
			if err != nil {
				t.Fatalf("describe: %v", err)
			}
			tree, err := sqlite.Frontend{}.Parse(rs[0].SQL)
			if err != nil {
				t.Fatal(err)
			}
			verdict := nullability.Analyze(sqlite.Profile{}, tree, rs[0], desc, cat, nil)
			for i, c := range desc.Columns {
				t.Logf("column %d %q: SrcRel=%d SrcAtt=%d -> nullable=%v",
					i, c.Name, c.SrcRel, c.SrcAtt, verdict[i])
			}

			stmt, _, err := conn.Prepare(rs[0].SQL)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			defer func() { _ = stmt.Close() }()
			sawNull := make([]bool, len(desc.Columns))
			nRows := 0
			for stmt.Step() {
				nRows++
				for i := range sawNull {
					if stmt.ColumnType(i) == sqlite3.NULL {
						sawNull[i] = true
					}
				}
			}
			if err := stmt.Err(); err != nil {
				t.Fatal(err)
			}
			if nRows == 0 {
				t.Fatal("seed data produced no rows; the case proves nothing")
			}
			requireNull(t, tc.null, desc, sawNull)
			for i := range verdict {
				if !verdict[i] && sawNull[i] {
					t.Errorf("SOUNDNESS VIOLATION: column %d %q claimed non-nullable but execution returned NULL (%s)",
						i, desc.Columns[i].Name, tc.note)
				}
				if verdict[i] && desc.Columns[i].Name == tc.notNull {
					t.Errorf("column %d %q is judged nullable (%s)", i, tc.notNull, tc.note)
				}
			}
		})
	}
}

// TestSQLiteNullabilityGuardedMultibyteOffset pins the F1a invariant
// ("nullability never narrows from a GUARDED fragment") for SQLite in
// the presence of multibyte skeleton text. rqlite/sql reports byte
// positions as rune counts; the frontend translates them to bytes, so
// a guarded `col IS NOT NULL` that sits after multibyte skeleton text
// still resolves to a location INSIDE its guard fragment. Without the
// translation the location is reported left of its true byte offset and
// lands in skeleton space, so the analyzer treats the guarded predicate
// as unconditional and narrows a column that is NULL in every guard-off
// shape — a silent soundness hole that no oracle backstops.
//
// The check is at the analyzer level (not execution) because the
// maximal rendering executed by the table-driven suite carries the
// guard ON, which filters the NULL row away; the unsoundness only
// surfaces in a guard-off shape at runtime. Asserting the per-query
// verdict stays nullable catches it deterministically for both shapes.
func TestSQLiteNullabilityGuardedMultibyteOffset(t *testing.T) {
	conn, ctx := acquireSQLiteWithSchema(t, sqliteNullSoundSchemaSQL)
	oracle := sqlite.NewOracle(conn)
	if err := conn.Exec(`
INSERT INTO orgs VALUES (1, 'acme');
INSERT INTO members VALUES (1, 'a@example.com', 1), (2, 'b@example.com', NULL);
INSERT INTO upd_members VALUES (1, 5);
`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// A long multibyte literal in the SELECT skeleton pushes the guarded
	// `m.org_id IS NOT NULL` many bytes past its rune index. The @when
	// value guard is a pure control fragment (no bind, one conjunct), so
	// it satisfies R9/R1 while keeping the IS NOT NULL GUARDED — it must
	// not narrow.
	src := "-- name: GuardedMultibyte :many\n" +
		"-- @column pad: text\n" +
		"SELECT m.email, m.org_id, 'あいうえおかきくけこさしすせそたちつてと' AS pad\n" +
		"FROM members AS m\n" +
		"WHERE TRUE\n" +
		"@when(mode = 1)\n" +
		"  AND m.org_id IS NOT NULL\n" +
		"@end\n" +
		"ORDER BY m.id;\n"

	q := compileSQLite(t, src)
	rs, err := ast.Renderings(sqlite.Profile{}, q)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := oracle.Describe(ctx, rs[0].SQL)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	tree, err := sqlite.Frontend{}.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	verdict := nullability.Analyze(sqlite.Profile{}, tree, rs[0], desc, cat, nil)
	// Column 1 is m.org_id — nullable in the catalog, narrowed only by an
	// UNCONDITIONAL IS NOT NULL. Here the IS NOT NULL is guarded, so the
	// verdict must stay nullable in every shape.
	if len(verdict) != 3 {
		t.Fatalf("verdict has %d columns, want 3", len(verdict))
	}
	if !verdict[1] {
		t.Errorf("SOUNDNESS: m.org_id claimed non-nullable, but its IS NOT NULL is GUARDED "+
			"(guard-off shapes return NULL); rune/byte offset confusion misread the guarded "+
			"conjunct as skeleton. verdict=%v", verdict)
	}
}

// TestSQLiteInsertSchemaQualifierDisablesNarrowing mirrors finding M8:
// rqlite's InsertStatement carries the database qualifier separately, and
// the facade used to drop it — so `INSERT INTO temp.t … RETURNING x` read
// as an unqualified target, HasUnresolvableProvenance() stayed false, and
// the bare name "t" cross-resolved to main.t's NOT NULL, narrowing the
// RETURNING column while the write (and its NULL) landed in temp.t. The
// db qualifier must reach the facade so narrowing is disabled wholesale
// (design 05 §2b). The execution half proves the divergence is real: the
// value written to temp.t IS NULL.
func TestSQLiteInsertSchemaQualifierDisablesNarrowing(t *testing.T) {
	conn, _ := acquireSQLiteWithSchema(t, `CREATE TABLE t (x INTEGER NOT NULL);`)
	if err := conn.Exec(`CREATE TEMP TABLE t (x INTEGER);`); err != nil {
		t.Fatalf("create temp table: %v", err)
	}

	const sql = `INSERT INTO temp.t (x) VALUES (NULL) RETURNING x`
	tree, err := sqlite.Frontend{}.Parse(sql)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !tree.HasUnresolvableProvenance() {
		t.Fatal("HasUnresolvableProvenance = false: the temp. qualifier on the INSERT target " +
			"was dropped, so narrowing stays enabled and main.t's NOT NULL x narrows a RETURNING " +
			"column whose write lands in temp.t (a provenance leak)")
	}

	stmt, _, err := conn.Prepare(sql)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer func() { _ = stmt.Close() }()
	if !stmt.Step() {
		t.Fatalf("RETURNING produced no row: %v", stmt.Err())
	}
	if stmt.ColumnType(0) != sqlite3.NULL {
		t.Fatalf("expected NULL from temp.t RETURNING x, got column type %v", stmt.ColumnType(0))
	}
}

func acquireSQLiteWithSchema(t *testing.T, schema string) (*sqlite3.Conn, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	conn, cleanup, err := devdb.AcquireSQLite(ctx, devdb.Config{
		ServerVersion: "3",
		SchemaSQL:     []string{schema},
	})
	if err != nil {
		t.Fatalf("acquire SQLite dev database: %v", err)
	}
	t.Cleanup(cleanup)
	return conn, ctx
}

// acquireWithSchema is acquire with a case-specific schema.
func acquireWithSchema(t *testing.T, schema string) (*pgx.Conn, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_DSN"),
		AllowDestructive: true,
		ServerVersion:    "16",
		SchemaSQL:        []string{schema},
	})
	if err != nil {
		t.Fatalf("acquire dev database: %v", err)
	}
	t.Cleanup(cleanup)
	return conn, ctx
}
