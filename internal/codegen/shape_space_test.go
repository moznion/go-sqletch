package codegen

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

const shapeSpaceTemplate = `-- name: Q :many
SELECT u.id FROM users AS u
@if-present(org)
JOIN members AS m ON m.user_id = u.id AND m.org = :org AND m.rank >= :floor
@endif
WHERE u.tenant = :tenant
@if-present(org, manager)
  AND m.manager = :manager
@endif
@if-present(after)
  AND u.id > :after
@endif
  AND u.rank >= :floor
@choose(sort)
@case(newest)
ORDER BY u.id DESC
@case(nearest)
ORDER BY u.rank - :floor
@end
LIMIT :limit;
`

// TestShapeSpace_AgainstHandWrittenSpec compares the enumerated shapes,
// and what the runtime composes for each, with an evaluator written by
// hand for this one template. The conformance tests compare the composer
// with the renderer, and both start from the same scanner and the same
// enumeration, so a dropped fragment or a missing shape would look right
// to them.
//
// All parameters have the same type and distinct values: a swapped pair
// changes the arguments.
func TestShapeSpace_AgainstHandWrittenSpec(t *testing.T) {
	values := map[string]any{"org": 1, "floor": 2, "tenant": 3, "manager": 4, "after": 5, "limit": 6}

	type call struct {
		sql  string
		args string
	}
	want := map[call]bool{}
	inputs := 0
	for _, org := range []bool{false, true} {
		for _, manager := range []bool{false, true} {
			for _, after := range []bool{false, true} {
				for _, nearest := range []bool{false, true} {
					inputs++
					var args []any
					bind := func(name string) string {
						i := slices.Index(args, values[name])
						if i < 0 {
							args = append(args, values[name])
							i = len(args) - 1
						}
						return fmt.Sprintf("$%d", i+1)
					}
					sql := "SELECT u.id FROM users AS u"
					if org {
						sql += " JOIN members AS m ON m.user_id = u.id AND m.org = " + bind("org") + " AND m.rank >= " + bind("floor")
					}
					sql += " WHERE u.tenant = " + bind("tenant")
					if org && manager {
						sql += " AND (m.manager = " + bind("manager") + ")"
					}
					if after {
						sql += " AND (u.id > " + bind("after") + ")"
					}
					sql += " AND u.rank >= " + bind("floor")
					if nearest {
						sql += " ORDER BY u.rank - " + bind("floor")
					} else {
						sql += " ORDER BY u.id DESC"
					}
					sql += " LIMIT " + bind("limit") + ";"
					want[call{sql, fmt.Sprint(args)}] = true
				}
			}
		}
	}

	file, diags := template.NewScanner(postgres.Profile{}).ScanFile("q.sql", []byte(shapeSpaceTemplate))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	q := file.Queries[0]
	vals := make([]any, len(q.ParamOrder))
	for i, name := range q.ParamOrder {
		vals[i] = values[name]
	}
	frags := BuildFrags(postgres.Profile{}, q)
	keys, truncated := shape.Enumerate(q, 0)
	if truncated || len(keys) != inputs {
		t.Errorf("enumerated %d shapes, want one per input (%d)", len(keys), inputs)
	}
	got := map[call]bool{}
	for _, k := range keys {
		sql, argIdx := runtime.Compose(frags, runtime.ShapeKey{Guards: k.Guards, Choices: k.Choices, Orders: k.Orders})
		c := call{strings.Join(strings.Fields(sql), " "), fmt.Sprint(runtime.BuildArgs(argIdx, vals))}
		got[c] = true
		if !want[c] {
			t.Errorf("shape %s is not in the spec:\n%s\n%s", k, c.sql, c.args)
		}
	}
	for c := range want {
		if !got[c] {
			t.Errorf("no shape produces:\n%s\n%s", c.sql, c.args)
		}
	}
	t.Logf("%d inputs, %d shapes, %d distinct SQL texts", inputs, len(keys), len(got))
}
