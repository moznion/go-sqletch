package rules

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// The caller chooses each key's direction, and for a descending key
// sqletch appends ` DESC` to the body. Verification renders the
// ascending form only, so a body that is a sort key by itself but not
// with ` DESC` after it (it carries its own direction or NULLS
// placement) used to pass `check` and fail in the database for every
// descending call. The body must be a sort key in both forms.
func TestOrderBy_KeyBodyMustAcceptDesc(t *testing.T) {
	type fe struct {
		name    string
		profile dialect.LexerProfile
		fe      dialect.Frontend
	}
	pg := fe{"postgres", postgres.Profile{}, postgres.Frontend{}}
	my := fe{"mysql", mysql.Profile{}, mysql.Frontend{}}
	lite := fe{"sqlite", sqlite.Profile{}, sqlite.Frontend{}}
	all := []fe{pg, my, lite}

	for _, tc := range []struct {
		body string
		on   []fe
		ok   bool
	}{
		{"u.id", all, true},
		{"lower(u.email)", all, true},
		{"u.a + u.b", all, true},
		{"u.email COLLATE \"C\"", []fe{pg}, true},
		{"u.email COLLATE nocase", []fe{lite}, true},
		{"u.id ASC", all, false},
		{"u.id DESC", all, false},
		{"u.id asc", all, false},
		{"u.id NULLS LAST", []fe{pg, lite}, false},
		{"u.id DESC NULLS FIRST", []fe{pg, lite}, false},
		{"u.id USING <", []fe{pg}, false},
	} {
		for _, f := range tc.on {
			t.Run(f.name+"/"+tc.body, func(t *testing.T) {
				o := &template.OrderBy{Param: "sort", Keys: []template.OrderKey{{Name: "k", Body: tc.body}}}
				diags := probeOrderKeys(f.profile, f.fe, o)
				if tc.ok {
					if len(diags) != 0 {
						t.Fatalf("unexpected diagnostics: %v", diags)
					}
					return
				}
				if len(diags) != 1 || diags[0].Code != diagnostics.CodeNodeIncomplete {
					t.Fatalf("want one %s, got %v", diagnostics.CodeNodeIncomplete, diags)
				}
				if !strings.Contains(diags[0].Message, "DESC") || diags[0].Hint == "" {
					t.Errorf("the diagnostic must name the appended DESC and carry a hint: %+v", diags[0])
				}
			})
		}
	}
}

// Through the whole R1 check, on the template a user writes.
func TestOrderBy_KeyWithDirectionIsRefused(t *testing.T) {
	src := "-- name: Bad :many\nSELECT u.id FROM users AS u\nWHERE TRUE\n@order-by(sort)\n@key(id)\nu.id ASC\n@end\n;\n"
	if diags := checkR1(t, src); !hasCode(diags, diagnostics.CodeNodeIncomplete) {
		t.Fatalf("want SQLETCH102, got %+v", diags)
	}
}

// A line comment after the direction must not hide it: the probe appends
// its own direction after the key's text, and without the newline that
// ends a trailing line comment the appended words would be comment text
// and the key would pass.
func TestOrderBy_KeyWithDirectionAndTrailingCommentIsRefused(t *testing.T) {
	for _, key := range []string{"u.id ASC -- note", "u.id DESC -- note"} {
		src := "-- name: Bad :many\nSELECT u.id FROM users AS u\nWHERE TRUE\n@order-by(sort)\n@key(id)\n" + key + "\n@end\n;\n"
		if diags := checkR1(t, src); !hasCode(diags, diagnostics.CodeNodeIncomplete) {
			t.Errorf("%q: want SQLETCH102, got %+v", key, diags)
		}
	}
}
