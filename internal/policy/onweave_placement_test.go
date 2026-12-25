package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// D2a soundness: which ON a null-extended occurrence's conjunct goes
// into, over unparenthesized join chains. An ON is this occurrence's
// only when its own join (or the join it is the left operand of) owns
// it. Whenever that is not certain Weave refuses (SQLETCH125) and
// Enforce does not credit a conjunct written there (SQLETCH124); when it
// is certain the query stays accepted.

func TestWeaveON_PlacementRefused(t *testing.T) {
	cases := []struct {
		name string
		kit  dialectKit
		// from holds the marker <C>: "" when woven, and a hand-written
		// scoping conjunct when enforced.
		from string
		// hand is the hand-scoped query when it differs from from.
		hand string
		why  string
		last bool // the diagnostic points at the last `orders`, not the first
	}{
		{
			// Leak: ON belongs to the FULL JOIN, whose right operand is
			// (orders CROSS JOIN plans).
			name: "CROSS JOIN nested under a FULL JOIN", kit: pgKit,
			from: "acc a FULL JOIN orders o CROSS JOIN plans p ON a.acc_id = o.acc_id<C>",
			why:  "CROSS JOIN",
		},
		{
			name: "CROSS JOIN nested under a LEFT JOIN", kit: pgKit,
			from: "acc a LEFT JOIN orders o CROSS JOIN plans p ON a.acc_id = o.acc_id<C>",
			why:  "CROSS JOIN",
		},
		{
			name: "CROSS JOIN with an ON of its own", kit: mysqlKit,
			from: "acc a LEFT JOIN (orders o CROSS JOIN plans p ON o.plan_id = p.plan_id<C>) ON a.acc_id = o.acc_id",
			why:  "CROSS JOIN",
		},
		{
			// The NATURAL join is complete at orders: the ON belongs to
			// the JOIN over (acc NATURAL LEFT JOIN orders), where the
			// conjunct would drop the null-extended rows.
			name: "NATURAL LEFT JOIN followed by JOIN", kit: pgKit,
			from: "acc a NATURAL LEFT JOIN orders o JOIN plans p ON p.owner_id = a.acc_id<C>",
			why:  "NATURAL",
		},
		{
			name: "NATURAL LEFT JOIN followed by JOIN", kit: mysqlKit,
			from: "acc a NATURAL LEFT JOIN orders o JOIN plans p ON p.owner_id = a.acc_id<C>",
			why:  "NATURAL",
		},
		{
			name: "NATURAL LEFT JOIN followed by JOIN", kit: sqliteKit,
			from: "acc a NATURAL LEFT JOIN orders o JOIN plans p ON p.owner_id = a.acc_id<C>",
			why:  "NATURAL",
		},
		{
			name: "NATURAL LEFT OUTER JOIN followed by JOIN", kit: pgKit,
			from: "acc a NATURAL LEFT OUTER JOIN orders o JOIN plans p ON p.owner_id = a.acc_id<C>",
			why:  "NATURAL",
		},
		{
			name: "NATURAL FULL JOIN followed by JOIN", kit: pgKit,
			from: "acc a NATURAL FULL JOIN orders o JOIN plans p ON p.owner_id = a.acc_id<C>",
			why:  "NATURAL",
		},
		{
			name: "NATURAL LEFT JOIN followed by RIGHT JOIN", kit: pgKit,
			from: "acc a NATURAL LEFT JOIN orders o RIGHT JOIN plans p ON p.owner_id = a.acc_id<C>",
			why:  "NATURAL",
		},
		{
			// Leak: OUTER is part of the introducing join keywords, so
			// the ON is the FULL JOIN's.
			name: "NATURAL LEFT OUTER JOIN right operand under a FULL JOIN", kit: pgKit,
			from: "plans p FULL JOIN acc a NATURAL LEFT OUTER JOIN orders o ON p.owner_id = a.acc_id<C>",
			why:  "NATURAL",
		},
		{
			// Leak: ONLY stands between the join keywords and the name.
			name: "NATURAL JOIN ONLY right operand under a FULL JOIN", kit: pgKit,
			from: "plans p FULL JOIN acc a NATURAL JOIN ONLY orders o ON p.owner_id = a.acc_id<C>",
			why:  "NATURAL",
		},
		{
			name: "NATURAL JOIN with a schema-qualified right operand", kit: pgKit,
			from: "plans p FULL JOIN acc a NATURAL JOIN public.orders o ON p.owner_id = a.acc_id<C>",
			why:  "NATURAL",
		},
		{
			// Leak: orders is on the preserved side of the RIGHT JOIN
			// that owns the first ON.
			name: "NATURAL JOIN with a database-qualified right operand", kit: mysqlKit,
			from: "z LEFT JOIN plans p RIGHT JOIN acc a NATURAL JOIN db.orders o ON p.owner_id = a.acc_id<C> ON z.id = p.id",
			why:  "NATURAL",
		},
		{
			// SQLite attaches an ON to the operand right before it and
			// lets an outer join have none.
			name: "ON-less LEFT JOIN followed by JOIN", kit: sqliteKit,
			from: "acc a LEFT JOIN orders o JOIN plans p ON p.owner_id = a.acc_id<C>",
			why:  "no ON expression of its own",
		},
		{
			// MATCH is a legal bare column that reads like an operator:
			// the end of this ON cannot be told from the next join.
			name: "ON end hidden behind an operator-like column", kit: pgKit,
			from: "acc a LEFT JOIN orders o ON o.x = match LEFT JOIN plans p ON p.owner_id = a.acc_id",
			hand: "acc a LEFT JOIN orders o ON o.x = match LEFT JOIN plans p ON p.owner_id = a.acc_id AND (o.tenant_id = 1)",
			why:  "could not be read",
		},
		{
			// Leak: TiDB swaps the operands of the parenthesized RIGHT
			// JOIN, so the two occurrences exchange their locations and
			// the preserved one looks like the null-extended one. (The
			// refusal points at the location the parser gave.)
			name: "self-join whose locations the parser exchanges", kit: mysqlKit,
			from: "z JOIN (orders o1 RIGHT JOIN orders o ON o1.k = o.k<C>) RIGHT JOIN acc a ON o.acc_id = a.acc_id",
			hand: "z JOIN (orders o1 RIGHT JOIN orders o ON o1.k = o.k AND (o.tenant_id = 1) AND (o1.tenant_id = 1)) RIGHT JOIN acc a ON o.acc_id = a.acc_id",
			why:  "the parser and the query text disagree",
			last: true,
		},
		{
			// Leak: SQLite allows a join modifier as an alias, so the
			// join that follows is the LEFT JOIN, which preserves orders.
			name: "alias spelled like a join modifier", kit: sqliteKit,
			from: "z LEFT JOIN (orders AS inner LEFT JOIN plans p ON inner.plan_id = p.plan_id) ON z.id = p.id",
			hand: "z LEFT JOIN (orders AS inner LEFT JOIN plans p ON inner.plan_id = p.plan_id AND (inner.tenant_id = 1)) ON z.id = p.id",
			why:  "cannot scope its own rows",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := tc.kit.scan(t, "SELECT 1 AS one FROM "+strings.ReplaceAll(tc.from, "<C>", ""))
			res := Weave(tc.kit.profile, tc.kit.fe, []Policy{literalTenant()}, q)
			if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
				got, _ := tc.kit.render(t, res.Query)
				t.Fatalf("want exactly one SQLETCH125, got %+v\nwoven: %s", res.Diags, got)
			}
			d := res.Diags[0]
			if !strings.Contains(d.Message, tc.why) {
				t.Errorf("message does not say %q: %s", tc.why, d.Message)
			}
			src := "-- name: Q :many\nSELECT 1 AS one FROM " + strings.ReplaceAll(tc.from, "<C>", "") + "\n"
			tab := strings.Index(src, "orders")
			if tc.last {
				tab = strings.LastIndex(src, "orders")
			}
			// PostgreSQL locates a qualified name at its qualifier.
			if tc.kit == pgKit && strings.Contains(src, "public.orders") {
				tab = strings.Index(src, "public.orders")
			}
			if d.Span.Start != tab || d.Span.End != tab+len("orders") {
				t.Errorf("span = %+v, want the orders reference at %d", d.Span, tab)
			}
			if got, _ := tc.kit.render(t, res.Query); strings.Contains(got, "tenant_id") {
				t.Errorf("a conjunct was woven anyway:\n%s", got)
			}

			handFrom := tc.hand
			if handFrom == "" {
				handFrom = strings.ReplaceAll(tc.from, "<C>", " AND (o.tenant_id = 1)")
			}
			hand := tc.kit.scan(t, "SELECT 1 AS one FROM "+handFrom)
			diags := tc.kit.enforce(t, hand, literalTenant())
			if len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
				t.Fatalf("want exactly one SQLETCH124, got %+v", diags)
			}
			if diags[0].Span != hand.HeaderSpan {
				t.Errorf("SQLETCH124 span = %+v, want the query header %+v", diags[0].Span, hand.HeaderSpan)
			}
		})
	}
}

func TestWeaveON_PlacementWoven(t *testing.T) {
	cases := []struct {
		name string
		kits []dialectKit
		from string // <C> marks where the conjunct belongs
	}{
		{
			name: "stacked ON under a RIGHT JOIN", kits: []dialectKit{pgKit, mysqlKit},
			from: "acc a RIGHT JOIN plans p LEFT JOIN orders o ON o.plan_id = p.plan_id<C> ON a.acc_id = p.owner_id",
		},
		{
			name: "stacked ON under an INNER JOIN", kits: []dialectKit{pgKit, mysqlKit},
			from: "acc a JOIN plans p LEFT JOIN orders o ON o.plan_id = p.plan_id<C> ON a.acc_id = p.owner_id",
		},
		{
			name: "stacked ON, designated relation in the middle", kits: []dialectKit{pgKit, mysqlKit},
			from: "acc a LEFT JOIN orders o JOIN plans p ON o.plan_id = p.plan_id<C> ON a.acc_id = o.acc_id",
		},
		{
			name: "stacked ON, designated relation in the middle of a FULL JOIN", kits: []dialectKit{pgKit},
			from: "acc a FULL JOIN orders o JOIN plans p ON o.plan_id = p.plan_id<C> ON a.acc_id = o.acc_id",
		},
		{
			name: "an OR in the outer ON does not wrap the inner one", kits: []dialectKit{pgKit, mysqlKit},
			from: "acc a JOIN plans p LEFT JOIN orders o ON o.plan_id = p.plan_id<C> ON a.acc_id = p.owner_id OR p.free",
		},
		{
			name: "stacked USING", kits: []dialectKit{pgKit, mysqlKit},
			from: "acc a JOIN plans p LEFT JOIN orders o ON o.plan_id = p.plan_id<C> USING (acc_id)",
		},
		{
			name: "parenthesized group as NATURAL right operand", kits: []dialectKit{pgKit, mysqlKit, sqliteKit},
			from: "acc a NATURAL LEFT JOIN (orders o JOIN plans p ON o.plan_id = p.plan_id<C>)",
		},
		{
			name: "NATURAL join earlier in the chain", kits: []dialectKit{pgKit, mysqlKit, sqliteKit},
			from: "acc a NATURAL JOIN plans p LEFT JOIN orders o ON o.plan_id = p.plan_id<C>",
		},
		{
			name: "NATURAL only in a comment", kits: []dialectKit{pgKit, mysqlKit, sqliteKit},
			from: "acc a LEFT JOIN /* NATURAL JOIN */ orders o ON o.acc_id = a.acc_id<C>",
		},
		{
			name: "CROSS JOIN right operand, then RIGHT JOIN", kits: []dialectKit{pgKit, mysqlKit},
			from: "acc a CROSS JOIN orders o RIGHT JOIN plans p ON o.plan_id = p.plan_id<C>",
		},
		{
			name: "ON-less inner join, then JOIN, null-extended farther out", kits: []dialectKit{sqliteKit},
			from: "z LEFT JOIN (acc a JOIN orders o JOIN plans p ON o.plan_id = p.plan_id<C>) ON z.id = a.id",
		},
		{
			name: "ON ending in a qualified operator-like column", kits: []dialectKit{pgKit, mysqlKit},
			from: "acc a LEFT JOIN orders o ON o.x = a.binary<C> LEFT JOIN plans p ON p.owner_id = a.acc_id",
		},
		{
			name: "ON ending in a bare operator-like column before WHERE", kits: []dialectKit{pgKit},
			from: "acc a LEFT JOIN orders o ON o.x = match<C> WHERE a.ok",
		},
	}
	for _, tc := range cases {
		for _, k := range tc.kits {
			t.Run(tc.name, func(t *testing.T) {
				pol := []Policy{literalTenant()}
				q := k.scan(t, "SELECT 1 AS one FROM "+strings.ReplaceAll(tc.from, "<C>", ""))
				res := Weave(k.profile, k.fe, pol, q)
				noDiags(t, res)
				want := "SELECT 1 AS one FROM " + strings.ReplaceAll(tc.from, "<C>", " AND (o.tenant_id = 1)")
				got, _ := k.render(t, res.Query)
				if got != want {
					t.Fatalf("woven:\n got: %s\nwant: %s", got, want)
				}
				if diags := k.enforce(t, res.Query, pol...); len(diags) != 0 {
					t.Errorf("Enforce rejects the woven query: %+v", diags)
				}
				// The hand-scoped spelling is recognized, not woven twice.
				again := Weave(k.profile, k.fe, pol, k.scan(t, want))
				noDiags(t, again)
				if got, _ := k.render(t, again.Query); got != want {
					t.Errorf("woven twice:\n got: %s", got)
				}
			})
		}
	}
}

// A conjunct written in the OUTER of two stacked ONs scopes nothing:
// Weave must add its own to the inner one, and Enforce must not credit
// the outer copy.
func TestWeaveON_StackedOuterConjunctNotCredited(t *testing.T) {
	const from = "SELECT 1 AS one FROM acc a RIGHT JOIN plans p LEFT JOIN orders o ON o.plan_id = p.plan_id<C> ON a.acc_id = p.owner_id AND (o.tenant_id = 1)"
	for _, k := range []dialectKit{pgKit, mysqlKit} {
		q := k.scan(t, strings.ReplaceAll(from, "<C>", ""))
		diags := k.enforce(t, q, literalTenant())
		if len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
			t.Errorf("want exactly one SQLETCH124, got %+v", diags)
		}
		res := Weave(k.profile, k.fe, []Policy{literalTenant()}, q)
		noDiags(t, res)
		want := strings.ReplaceAll(from, "<C>", " AND (o.tenant_id = 1)")
		if got, _ := k.render(t, res.Query); got != want {
			t.Errorf("woven:\n got: %s\nwant: %s", got, want)
		}
	}
}

// The same placement holds in every core that reaches the ON scan: a
// set-operation branch, a CTE body, a FROM subquery, and a sublink.
func TestWeaveON_PlacementInNestedCores(t *testing.T) {
	const (
		stacked = "acc a RIGHT JOIN plans p LEFT JOIN orders o ON o.plan_id = p.plan_id<C> ON a.acc_id = p.owner_id"
		cross   = "acc a FULL JOIN orders o CROSS JOIN plans p ON a.acc_id = o.acc_id<C>"
		natural = "acc a NATURAL LEFT JOIN orders o JOIN plans p ON p.owner_id = a.acc_id<C>"
	)
	// The leading operand ends in a NATURAL join, so join keywords of
	// one core must not be read as another's.
	for name, frame := range map[string]string{
		"set-operation branch": "SELECT 1 AS one FROM acc NATURAL JOIN plans UNION ALL SELECT 1 AS one FROM <F> ORDER BY 1",
		"CTE body":             "WITH w AS (SELECT 1 AS one FROM <F>) SELECT one FROM w NATURAL JOIN plans",
		"FROM subquery":        "SELECT d.one FROM acc NATURAL JOIN (SELECT 1 AS one FROM <F>) d",
		"sublink":              "SELECT x.id FROM acc x WHERE x.id IN (SELECT 1 FROM <F>)",
	} {
		t.Run(name, func(t *testing.T) {
			k, pol := pgKit, literalTenant()
			body := func(from, conj string) string {
				return strings.ReplaceAll(frame, "<F>", strings.ReplaceAll(from, "<C>", conj))
			}
			res := Weave(k.profile, k.fe, []Policy{pol}, k.scan(t, body(stacked, "")))
			noDiags(t, res)
			want := body(stacked, " AND (o.tenant_id = 1)")
			if got, _ := k.render(t, res.Query); got != want {
				t.Errorf("woven:\n got: %s\nwant: %s", got, want)
			}
			if diags := k.enforce(t, res.Query, pol); len(diags) != 0 {
				t.Errorf("Enforce rejects the woven query: %+v", diags)
			}
			for _, from := range []string{cross, natural} {
				res := Weave(k.profile, k.fe, []Policy{pol}, k.scan(t, body(from, "")))
				if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
					t.Errorf("want exactly one SQLETCH125 for %s, got %+v", from, res.Diags)
				}
				diags := k.enforce(t, k.scan(t, body(from, " AND (o.tenant_id = 1)")), pol)
				if len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
					t.Errorf("want exactly one SQLETCH124 for %s, got %+v", from, diags)
				}
			}
		})
	}
}
