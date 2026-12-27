package shape_test

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
)

// check rejects a template whose interaction rendering fails, so each of
// them must be a shape a caller can reach: otherwise check would refuse
// templates that work. The pairs keep every fragment active, as the
// maximal query does, so there the conditions of @when may contradict
// each other.
func TestInteractionRenderingsAreReachableShapes(t *testing.T) {
	const src = `-- name: Q :many
SELECT
@choose(proj)
@case(a)
u.a
@case(b)
u.b
@end
 AS v, count(*) AS n
FROM users AS u
@if-present(org)
JOIN members AS m ON m.org = :org AND m.at <= :p
@endif
WHERE u.due < :p
@if-present(org, status)
  AND (u.status = :status OR u.a = :p OR u.org = :org)
@endif
@when(mode != 'x')
  AND u.b = :p
@end
@when(archived = true)
  AND u.c = :p
@end
@when(archived = false)
  AND u.d = :p
@end
@choose(grp)
@case(ab)
GROUP BY u.a, u.b
@case(p)
GROUP BY u.a, u.b, :p::text
@default
GROUP BY u.b, u.a
@end
@order-by(sort)
@key(n)
n
@key(p)
:p::text
@default
ORDER BY u.a
@end
;
`
	file, diags := template.NewScanner(postgres.Profile{}).ScanFile("q.sql", []byte(src))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	q := file.Queries[0]
	enumerated, reachable := map[string]bool{}, map[string]bool{}
	keys, truncated := shape.Enumerate(q, 10000)
	if truncated {
		t.Fatal("fixture exceeds the cap")
	}
	for _, k := range keys {
		r, err := ast.RenderShape(postgres.Profile{}, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		if err != nil {
			t.Fatal(err)
		}
		enumerated[r.SQL] = true
		if ast.GuardsPossible(q, k.Guards) {
			reachable[r.SQL] = true
		}
	}
	rs, err := ast.Renderings(postgres.Profile{}, q)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rs {
		if r.Kind != ast.RenderInteraction {
			continue
		}
		n++
		if strings.HasPrefix(r.Shape, "guards-") && !reachable[r.SQL] || !enumerated[r.SQL] {
			t.Errorf("%s is no reachable shape:\n%s", r.Shape, r.SQL)
		}
	}
	if n < 10 {
		t.Errorf("only %d interactions; the fixture no longer exercises them", n)
	}
	t.Logf("%d interactions among %d shapes", n, len(keys))
}
