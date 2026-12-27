package cli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
)

// scriptedOracle answers from a function of the SQL, so a test can make
// one shape's types differ without a server.
type scriptedOracle struct {
	dialect.Oracle
	describe func(sql string) (dialect.Desc, error)
	planned  []string
}

func (o *scriptedOracle) Describe(_ context.Context, sql string) (dialect.Desc, error) {
	return o.describe(sql)
}

func (o *scriptedOracle) Plan(_ context.Context, sql string) error {
	o.planned = append(o.planned, sql)
	return nil
}

func (o *scriptedOracle) Snapshot(context.Context) (*cache.Catalog, error) {
	return nil, errors.New("not scripted")
}

const verifyShapesTemplate = `-- name: Q :many
SELECT u.id, :as_of AS as_of
FROM users AS u
@if-present(org)
JOIN members AS m ON m.user_id = u.id AND m.org = :org AND m.joined_at <= :as_of
@endif
@if-present(other)
JOIN others AS o ON o.user_id = u.id AND o.other = :other
@endif
ORDER BY u.id;
`

func verifyShapesFixture(t *testing.T, dialectName, src string) (driver, *template.QueryTemplate, []ast.Rendering, []shape.Key) {
	t.Helper()
	drv := driverFor(config.Config{Dialect: dialectName})
	file, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(src))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	q := file.Queries[0]
	rs, err := ast.Renderings(drv.profile, q)
	if err != nil {
		t.Fatal(err)
	}
	keys, truncated := shape.EnumerateExpand(q, 100, drv.expandIn)
	if truncated {
		t.Fatal("fixture exceeds the cap")
	}
	return drv, q, rs, keys
}

func TestVerifyShapes_TypesDependOnAGuard(t *testing.T) {
	const wantSpanText = ":as_of"
	drv, q, rs, keys := verifyShapesFixture(t, "postgres", verifyShapesTemplate)

	int8T := dialect.TypeRef{OID: 20, Name: "int8"}
	textT := dialect.TypeRef{OID: 25, Name: "text"}
	tsT := dialect.TypeRef{OID: 1184, Name: "timestamptz"}
	// PostgreSQL's behavior: the join decides the type of :as_of, and
	// without it the parameter falls back to text.
	describe := func(asOfWithoutJoin dialect.TypeRef) func(string) (dialect.Desc, error) {
		return func(sql string) (dialect.Desc, error) {
			asOf := asOfWithoutJoin
			params := []dialect.TypeRef{}
			if strings.Contains(sql, "members") {
				asOf = tsT
				params = append(params, int8T)
			}
			params = slices.Insert(params, 0, asOf)
			if strings.Contains(sql, "others") {
				params = append(params, int8T)
			}
			return dialect.Desc{
				Columns: []dialect.ColumnDesc{{Name: "id", Type: int8T}, {Name: "as_of", Type: asOf}},
				Params:  params,
			}, nil
		}
	}

	t.Run("agreeing types pass", func(t *testing.T) {
		o := &scriptedOracle{describe: describe(tsT)}
		n, diags, err := verifyShapes(context.Background(), drv, o, q, rs, keys)
		if err != nil || len(diags) != 0 || n != 4 || len(o.planned) != 4 {
			t.Fatalf("verified=%d planned=%d diags=%+v err=%v, want 4 shapes and no diagnostics", n, len(o.planned), diags, err)
		}
	})

	t.Run("departing types are reported once", func(t *testing.T) {
		o := &scriptedOracle{describe: describe(textT)}
		n, diags, err := verifyShapes(context.Background(), drv, o, q, rs, keys)
		if err != nil {
			t.Fatal(err)
		}
		// Shapes 0 and 2 lack the join; both depart, 1 and 3 pass.
		if n != 2 {
			t.Errorf("verified = %d, want 2", n)
		}
		if len(diags) != 2 || diags[0].Code != diagnostics.CodeColumnAgreement || diags[1].Code != diagnostics.CodeParamAgreement {
			t.Fatalf("diags = %+v, want one SQLETCH210 and one SQLETCH211", diags)
		}
		for _, d := range diags {
			for _, want := range []string{"g=0", "text", "timestamptz"} {
				if !strings.Contains(d.Message, want) {
					t.Errorf("message %q does not name %q", d.Message, want)
				}
			}
		}
		// The occurrence to cast is the one outside the guard.
		span := diags[1].Span
		if got := verifyShapesTemplate[span.Start:span.End]; got != wantSpanText || span.Start > strings.Index(verifyShapesTemplate, "FROM") {
			t.Errorf("span covers %q at %d, want the unguarded :as_of", got, span.Start)
		}
	})
}

// With f = true and f = false one of the two joins is always there. The
// enumeration also yields the shapes with neither and both; the first has
// other types, and no call composes it.
func TestVerifyShapes_SkipsContradictoryWhens(t *testing.T) {
	drv, q, rs, keys := verifyShapesFixture(t, "postgres", `-- name: Q :many
SELECT u.id FROM users AS u
@when(f = true)
JOIN members AS a ON a.at <= :at
@end
@when(f = false)
JOIN members AS b ON b.at > :at
@end
WHERE u.due < :at;
`)
	o := &scriptedOracle{describe: func(sql string) (dialect.Desc, error) {
		if strings.Contains(sql, "members") {
			return dialect.Desc{Params: []dialect.TypeRef{{OID: 1184, Name: "timestamptz"}}}, nil
		}
		return dialect.Desc{Params: []dialect.TypeRef{{OID: 1082, Name: "date"}}}, nil
	}}
	n, diags, err := verifyShapes(context.Background(), drv, o, q, rs, keys)
	if err != nil || len(diags) != 0 || n != 2 || len(keys) != 4 {
		t.Fatalf("verified=%d of %d diags=%+v err=%v, want 2 of 4 and no diagnostics", n, len(keys), diags, err)
	}
}

// A shape the server rejects outright is still SQLETCH202, and does not
// hide the shapes after it.
func TestVerifyShapes_DescribeErrorKeepsGoing(t *testing.T) {
	drv, q, rs, keys := verifyShapesFixture(t, "postgres", verifyShapesTemplate)
	o := &scriptedOracle{describe: func(sql string) (dialect.Desc, error) {
		if !strings.Contains(sql, "members") {
			return dialect.Desc{}, &dialect.OracleError{Msg: "boom"}
		}
		return dialect.Desc{}, nil
	}}
	n, diags, err := verifyShapes(context.Background(), drv, o, q, rs, keys)
	if err != nil || n != 2 || len(diags) != 2 || diags[0].Code != diagnostics.CodeOracleFailure {
		t.Fatalf("verified=%d diags=%+v err=%v, want 2 verified and 2 SQLETCH202", n, diags, err)
	}
}

// Tier 2: an untyped expression (OID 0) and a wire type that maps to the
// same Go type are not disagreements; another Go type is.
func TestVerifyShapes_Tier2ComparesGoTypes(t *testing.T) {
	const src = `-- name: Q :many
-- @param org: BIGINT
SELECT u.id
FROM users AS u
WHERE TRUE
@if-present(org)
  AND u.org = :org
@endif
;
`
	drv, q, rs, keys := verifyShapesFixture(t, "mysql", src)
	typ := func(name string) dialect.TypeRef {
		tr, ok := drv.typeByName(name)
		if !ok {
			t.Fatalf("no type %q", name)
		}
		return tr
	}
	for _, tc := range []struct {
		name    string
		without dialect.TypeRef
		want    int
	}{
		{"same", typ("varchar"), 0},
		{"same Go type", typ("char"), 0},
		{"untyped", dialect.TypeRef{}, 0},
		{"other Go type", typ("bigint"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &scriptedOracle{describe: func(sql string) (dialect.Desc, error) {
				ty := typ("varchar")
				if !strings.Contains(sql, "u.org") {
					ty = tc.without
				}
				return dialect.Desc{Columns: []dialect.ColumnDesc{{Name: "id", Type: ty}}}, nil
			}}
			_, diags, err := verifyShapes(context.Background(), drv, o, q, rs, keys)
			if err != nil || len(diags) != tc.want {
				t.Fatalf("diags = %+v err = %v, want %d", diags, err, tc.want)
			}
		})
	}
}
