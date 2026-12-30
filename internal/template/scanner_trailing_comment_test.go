package template

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// A body that ends in a line comment keeps the newline that ends the
// comment: the text composed after a body (a separator, DESC, a closing
// parenthesis, the skeleton text on the terminator's line) would
// otherwise be part of the comment.
func TestScan_BodyEndingInLineCommentKeepsItsNewline(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id FROM users AS u
@if-present(org)
  JOIN orgs AS g ON g.id = u.org_id AND g.id = :org -- join note
@endif
WHERE u.active
@if-present(email)
  AND u.email = :email -- conjunct note
@endif
@if-present(name)
  AND u.name = :name /* block */
@endif
@if-present(tag)
  AND u.tag = '-- not a comment'
@endif
  AND @filter-tree(f)
@predicate(by_age)
  u.age > :age -- predicate note
@end
@order-by(sort)
@key(id) u.id -- key note
@key(email) u.email
@default
  ORDER BY u.id -- default order note
@end
LIMIT 10;

-- name: C :many
SELECT u.id FROM users AS u
WHERE u.active
@choose(mode)
@case(a)
  ORDER BY u.kind -- case note
@default
  ORDER BY u.id -- default note
@end
LIMIT 10;
`
	f := scanClean(t, src)
	var got []string
	for _, it := range append(f.Queries[0].Items, f.Queries[1].Items...) {
		switch v := it.(type) {
		case *IfPresent:
			got = append(got, v.Body)
		case *Choose:
			for _, c := range v.Cases {
				got = append(got, c.Body)
			}
			got = append(got, v.Default.Body)
		case *FilterTree:
			for _, p := range v.Predicates {
				got = append(got, p.Body)
			}
		case *OrderBy:
			for _, k := range v.Keys {
				got = append(got, k.Body)
			}
			got = append(got, v.Default.Body)
		}
	}
	want := []string{
		"JOIN orgs AS g ON g.id = u.org_id AND g.id = :org -- join note\n",
		"u.email = :email -- conjunct note\n",
		"u.name = :name /* block */",
		"u.tag = '-- not a comment'",
		"u.age > :age -- predicate note\n",
		"u.id -- key note\n",
		"u.email",
		"ORDER BY u.id -- default order note\n",
		"ORDER BY u.kind -- case note\n",
		"ORDER BY u.id -- default note\n",
	}
	if len(got) != len(want) {
		t.Fatalf("bodies = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("body %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// The formatter writes its own newline after a body, so the kept
// newline must not become a blank line, and formatting stays a fixpoint.
func TestFormat_BodyEndingInLineComment(t *testing.T) {
	src := `-- name: Q :many
SELECT u.id FROM users AS u
WHERE u.active
@if-present(email)
  AND u.email = :email -- conjunct note
@endif
@order-by(sort)
@key(id)
u.id -- key note
@key(email)
u.email
@end
LIMIT 10;
`
	out, diags := Format(postgres.Profile{}, "q.sql", []byte(src))
	if len(diags) != 0 {
		t.Fatalf("format: %+v", diags)
	}
	if string(out) != src {
		t.Errorf("formatted:\n%s\nwant:\n%s", out, src)
	}
}
