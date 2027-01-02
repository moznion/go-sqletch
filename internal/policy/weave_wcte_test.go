package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// Security finding F9 (CWE-863, owner decision 2026-10-21): a
// data-modifying CTE (PostgreSQL wCTE) can UPDATE/DELETE/upsert a
// designated table under an outer statement of a kind the policy does
// not cover. Applicability used to key only on the OUTER kind, so the
// nested modification was silently outside the policy — no weave, no
// SQLETCH125, no SQLETCH124. When the nested DML's own kind is covered
// the policy is active and the statement is refused, whatever the outer
// kind.

func postsPolicy(kinds ...dialect.StmtKind) Policy {
	return Policy{
		Name:      "tenant_scope",
		Tables:    []string{"posts"},
		Predicate: "{}.tenant_id = :tenant_id",
		ParamName: "tenant_id",
		ParamType: "bigint",
		Kinds:     kinds,
	}
}

var wcteRefusals = []struct {
	name  string
	src   string
	kinds []dialect.StmtKind
}{
	{
		name:  "DELETE wCTE under INSERT, applies_to [update, delete]",
		src:   "-- name: Q :exec\nWITH d AS (DELETE FROM posts WHERE id = :id RETURNING *) INSERT INTO posts_archive SELECT * FROM d\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate, dialect.StmtDelete},
	},
	{
		name:  "UPDATE wCTE under SELECT, applies_to [update, delete]",
		src:   "-- name: Q :many\nWITH u AS (UPDATE posts SET title = :title WHERE id = :id RETURNING id) SELECT id FROM u\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate, dialect.StmtDelete},
	},
	{
		name:  "DELETE wCTE under SELECT, applies_to [delete]",
		src:   "-- name: Q :many\nWITH d AS (DELETE FROM posts WHERE id = :id RETURNING id) SELECT id FROM d\n",
		kinds: []dialect.StmtKind{dialect.StmtDelete},
	},
	{
		name:  "upsert wCTE under SELECT, applies_to [update]",
		src:   "-- name: Q :many\nWITH i AS (INSERT INTO posts (id, title) VALUES (:id, :title) ON CONFLICT (id) DO UPDATE SET title = excluded.title RETURNING id) SELECT id FROM i\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate},
	},
	{
		name:  "upsert wCTE under INSERT, applies_to [update]",
		src:   "-- name: Q :exec\nWITH i AS (INSERT INTO posts (id, title) VALUES (:id, :title) ON CONFLICT (id) DO UPDATE SET title = excluded.title RETURNING id) INSERT INTO audit (post_id) SELECT id FROM i\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate},
	},
	{
		name:  "UPDATE wCTE under DELETE of another table, applies_to [update]",
		src:   "-- name: Q :exec\nWITH u AS (UPDATE posts SET title = :title WHERE id = :id RETURNING id) DELETE FROM drafts WHERE post_id IN (SELECT id FROM u)\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate},
	},
	{
		name:  "MERGE wCTE that updates, under SELECT, applies_to [update, delete]",
		src:   "-- name: Q :many\nWITH m AS (MERGE INTO posts AS p USING incoming AS i ON p.id = i.id AND i.batch = :batch WHEN MATCHED THEN UPDATE SET title = i.title RETURNING p.id) SELECT id FROM m\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate, dialect.StmtDelete},
	},
	{
		name:  "MERGE wCTE whose second action deletes, under INSERT, applies_to [delete]",
		src:   "-- name: Q :exec\nWITH m AS (MERGE INTO posts AS p USING incoming AS i ON p.id = i.id WHEN MATCHED AND i.keep THEN UPDATE SET title = i.title WHEN MATCHED THEN DELETE RETURNING p.id) INSERT INTO audit (post_id) SELECT id FROM m\n",
		kinds: []dialect.StmtKind{dialect.StmtDelete},
	},
	// A table the nested statement only READS decides which rows it
	// writes, like one a top-level UPDATE/DELETE reads (§D6).
	{
		name:  "read in UPDATE … FROM under SELECT",
		src:   "-- name: Q :many\nWITH u AS (UPDATE accounts SET note = p.note FROM posts p WHERE p.id = :id RETURNING accounts.note) SELECT note FROM u\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate, dialect.StmtDelete},
	},
	{
		name:  "read in DELETE … USING under SELECT",
		src:   "-- name: Q :many\nWITH d AS (DELETE FROM accounts USING posts p WHERE p.id = accounts.id RETURNING accounts.id) SELECT id FROM d\n",
		kinds: []dialect.StmtKind{dialect.StmtDelete},
	},
	{
		name:  "read in a subquery of an UPDATE wCTE",
		src:   "-- name: Q :many\nWITH u AS (UPDATE accounts SET note = (SELECT p.note FROM posts p WHERE p.id = :id) RETURNING note) SELECT note FROM u\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate},
	},
	{
		name:  "read in RETURNING of a DELETE wCTE",
		src:   "-- name: Q :many\nWITH d AS (DELETE FROM accounts RETURNING (SELECT max(p.note) FROM posts p)) SELECT * FROM d\n",
		kinds: []dialect.StmtKind{dialect.StmtDelete},
	},
	{
		name:  "read in a DELETE wCTE under INSERT",
		src:   "-- name: Q :exec\nWITH d AS (DELETE FROM accounts USING posts p WHERE p.id = accounts.id RETURNING accounts.id) INSERT INTO log (id) SELECT id FROM d\n",
		kinds: []dialect.StmtKind{dialect.StmtDelete},
	},
	{
		name:  "read in a DELETE wCTE under UPDATE",
		src:   "-- name: Q :exec\nWITH d AS (DELETE FROM accounts USING posts p WHERE p.id = accounts.id RETURNING accounts.id) UPDATE log SET n = 1 WHERE id IN (SELECT id FROM d)\n",
		kinds: []dialect.StmtKind{dialect.StmtDelete},
	},
	{
		name:  "read in MERGE … THEN DELETE under SELECT",
		src:   "-- name: Q :many\nWITH m AS (MERGE INTO drafts AS p USING posts AS i ON p.id = i.id WHEN MATCHED THEN DELETE RETURNING p.id) SELECT id FROM m\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate, dialect.StmtDelete},
	},
	{
		name:  "read through another CTE",
		src:   "-- name: Q :many\nWITH s AS (SELECT p.id FROM posts p), t AS (SELECT id FROM s), u AS (UPDATE accounts SET note = 'x' FROM t WHERE t.id = accounts.id RETURNING accounts.id) SELECT id FROM u\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate},
	},
	{
		name:  "read through the rows another wCTE returns",
		src:   "-- name: Q :many\nWITH d AS (DELETE FROM posts RETURNING id), u AS (UPDATE accounts SET note = 'x' FROM d WHERE d.id = accounts.id RETURNING accounts.id) SELECT id FROM u\n",
		kinds: []dialect.StmtKind{dialect.StmtUpdate},
	},
	{
		name:  "read in the second wCTE",
		src:   "-- name: Q :many\nWITH d AS (UPDATE posts SET n = 1 WHERE id = :id RETURNING id), e AS (DELETE FROM accounts USING posts p RETURNING 1) SELECT id FROM d\n",
		kinds: []dialect.StmtKind{dialect.StmtDelete},
	},
}

func TestWeaveWCTE_CoveredNestedDMLRefused(t *testing.T) {
	for _, tc := range wcteRefusals {
		t.Run(tc.name, func(t *testing.T) {
			q := scanOne(t, tc.src)
			res := weaveOne(t, tc.src, postsPolicy(tc.kinds...))
			if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
				t.Fatalf("want exactly one SQLETCH125, got %+v", res.Diags)
			}
			if !strings.Contains(res.Diags[0].Message, "data-modifying") {
				t.Errorf("message should name the data-modifying CTE: %q", res.Diags[0].Message)
			}
			if !strings.Contains(res.Diags[0].Message, `"posts"`) {
				t.Errorf("message should name the designated table: %q", res.Diags[0].Message)
			}
			if len(res.Woven) != 0 || renderSQL(t, res.Query) != renderSQL(t, q) {
				t.Errorf("a refused query must not be woven: %s", renderSQL(t, res.Query))
			}
		})
	}
}

// Enforce is the weaver-regression backstop: fed the (unwoven)
// template directly, it must flag the nested modification (SQLETCH124)
// rather than credit it.
func TestEnforceWCTE_CoveredNestedDMLFlagged(t *testing.T) {
	for _, tc := range wcteRefusals {
		t.Run(tc.name, func(t *testing.T) {
			diags := enforceOn(t, scanOne(t, tc.src), postsPolicy(tc.kinds...))
			if len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
				t.Fatalf("want exactly one SQLETCH124, got %+v", diags)
			}
		})
	}
}

// The policy being active, an opt-out is honored (no SQLETCH125/124) and
// is not a stale opt-out (SQLETCH126).
func TestWCTE_OptOutHonored(t *testing.T) {
	src := "-- name: Q :many\n-- @policy-optout: tenant_scope (admin purge)\n" +
		"WITH d AS (DELETE FROM posts WHERE id = :id RETURNING id) SELECT id FROM d\n"
	pol := postsPolicy(dialect.StmtDelete)
	noDiags(t, weaveOne(t, src, pol))
	if diags := enforceOn(t, scanOne(t, src), pol); len(diags) != 0 {
		t.Errorf("opt-out on an active wCTE policy flagged: %+v", diags)
	}
}

// Must-stay: the refusal keys on the nested DML's kind AND target.
// A wCTE that modifies a non-designated table, a nested kind the policy
// does not cover, a DO NOTHING upsert, or a plain nested INSERT stays
// outside the policy exactly as before.
func TestWCTE_UncoveredOrUndesignatedUnaffected(t *testing.T) {
	cases := []struct {
		name  string
		src   string
		kinds []dialect.StmtKind
	}{
		{
			name:  "wCTE deletes a non-designated table",
			src:   "-- name: Q :exec\nWITH d AS (DELETE FROM drafts WHERE id = :id RETURNING *) INSERT INTO drafts_archive SELECT * FROM d\n",
			kinds: []dialect.StmtKind{dialect.StmtUpdate, dialect.StmtDelete},
		},
		{
			name:  "nested DELETE kind not covered",
			src:   "-- name: Q :exec\nWITH d AS (DELETE FROM posts WHERE id = :id RETURNING *) INSERT INTO posts_archive SELECT * FROM d\n",
			kinds: []dialect.StmtKind{dialect.StmtUpdate},
		},
		{
			name:  "nested DO NOTHING upsert",
			src:   "-- name: Q :many\nWITH i AS (INSERT INTO posts (id) VALUES (:id) ON CONFLICT (id) DO NOTHING RETURNING id) SELECT id FROM i\n",
			kinds: []dialect.StmtKind{dialect.StmtUpdate},
		},
		{
			name:  "nested MERGE that only inserts",
			src:   "-- name: Q :many\nWITH m AS (MERGE INTO posts AS p USING incoming AS i ON p.id = i.id WHEN NOT MATCHED THEN INSERT (id) VALUES (i.id) RETURNING p.id) SELECT id FROM m\n",
			kinds: []dialect.StmtKind{dialect.StmtUpdate, dialect.StmtDelete},
		},
		{
			name:  "nested MERGE whose action is not covered",
			src:   "-- name: Q :many\nWITH m AS (MERGE INTO posts AS p USING incoming AS i ON p.id = i.id WHEN MATCHED THEN DELETE RETURNING p.id) SELECT id FROM m\n",
			kinds: []dialect.StmtKind{dialect.StmtUpdate},
		},
		{
			name:  "nested MERGE into a non-designated table",
			src:   "-- name: Q :many\nWITH m AS (MERGE INTO drafts AS p USING incoming AS i ON p.id = i.id WHEN MATCHED THEN DELETE RETURNING p.id) SELECT id FROM m\n",
			kinds: []dialect.StmtKind{dialect.StmtUpdate, dialect.StmtDelete},
		},
		{
			name:  "nested plain INSERT",
			src:   "-- name: Q :many\nWITH i AS (INSERT INTO posts (id) VALUES (:id) RETURNING id) SELECT id FROM i\n",
			kinds: []dialect.StmtKind{dialect.StmtUpdate, dialect.StmtDelete},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := scanOne(t, tc.src)
			res := weaveOne(t, tc.src, postsPolicy(tc.kinds...))
			noDiags(t, res)
			if len(res.Woven) != 0 || renderSQL(t, res.Query) != renderSQL(t, q) {
				t.Errorf("query altered: %s", renderSQL(t, res.Query))
			}
			if diags := enforceOn(t, q, postsPolicy(tc.kinds...)); len(diags) != 0 {
				t.Errorf("enforcement flagged: %+v", diags)
			}
		})
	}
}

// A wCTE living only in a non-first @choose alternative is invisible to
// the maximal rendering; the nested-DML refusal must still see it (the
// overread scan carries every non-maximal rendering's NestedDML). The
// outer kind (SELECT) is uncovered, so the plain overread refusal does
// not fire — only the nested-DML rule can.
func TestWCTE_NonMaximalChooseAlternativeRefused(t *testing.T) {
	src := "-- name: Q :many\n" +
		"SELECT id FROM drafts\n" +
		"@choose(sort)\n" +
		"@case(by_id)\n" +
		"ORDER BY id\n" +
		"@case(purge)\n" +
		"ORDER BY (WITH d AS (DELETE FROM posts RETURNING id) SELECT max(id) FROM d)\n" +
		"@end\n"
	pol := postsPolicy(dialect.StmtDelete)
	res := weaveOne(t, src, pol)
	if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
		t.Fatalf("want exactly one SQLETCH125, got %+v", res.Diags)
	}
	diags := enforceOn(t, scanOne(t, src), pol)
	if len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
		t.Fatalf("want exactly one SQLETCH124, got %+v", diags)
	}
}

// A read answers to the nested statement's own kind or select, never to
// the other kind, and the body of a CTE that no covered statement reads is
// outside the policy.
func TestWCTE_UncoveredReadsUnaffected(t *testing.T) {
	for _, tc := range []struct {
		body string
		kind dialect.StmtKind
	}{
		{"WITH u AS (UPDATE accounts SET note = p.note FROM posts p RETURNING accounts.id) SELECT id FROM u", dialect.StmtDelete},
		{"WITH d AS (DELETE FROM accounts USING posts p RETURNING accounts.id) SELECT id FROM d", dialect.StmtUpdate},
		{"WITH i AS (INSERT INTO accounts (id) SELECT p.id FROM posts p RETURNING id) SELECT id FROM i", dialect.StmtUpdate},
		{"WITH s AS (SELECT p.id FROM posts p), u AS (UPDATE accounts SET note = 'x' RETURNING id) SELECT u.id FROM u, s", dialect.StmtUpdate},
		{"WITH u AS (UPDATE posts SET note = 'x' RETURNING id) SELECT id FROM u", dialect.StmtDelete},
	} {
		src := "-- name: Q :many\n" + tc.body + "\n"
		res := weaveOne(t, src, postsPolicy(tc.kind))
		noDiags(t, res)
		if len(res.Woven) != 0 {
			t.Errorf("woven: %s", tc.body)
		}
		if diags := enforceOn(t, scanOne(t, src), postsPolicy(tc.kind)); len(diags) != 0 {
			t.Errorf("%s: %+v", tc.body, diags)
		}
	}
}
