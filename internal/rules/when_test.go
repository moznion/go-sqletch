package rules

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
)

const whenTemplate = `-- name: ListItems :many
SELECT u.id FROM users AS u
WHERE TRUE
@when(include_deleted = false)
  AND u.status != 'deleted'
@end
@when(min_id != 0)
  AND u.id >= :min_id
@end
;
`

func TestWhen_LexicalAndShapes(t *testing.T) {
	q := scanOne(t, whenTemplate)
	if diags := CheckLexical(postgres.Profile{}, q); len(diags) != 0 {
		t.Fatalf("lexical: %+v", diags)
	}
	// Control params are required, never optional.
	if q.Params["include_deleted"].Optional || q.Params["min_id"].Optional {
		t.Error("@when params must be required")
	}
	if diags := checkR1(t, whenTemplate); len(diags) != 0 {
		t.Fatalf("R1: %+v", diags)
	}
	keys, _ := shape.Enumerate(q, 0)
	if len(keys) != 4 {
		t.Fatalf("shapes = %d, want 4 (2 value atoms)", len(keys))
	}
	fe := postgres.Frontend{}
	for _, k := range keys {
		r, err := ast.RenderShape(postgres.Profile{}, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fe.Parse(r.SQL); err != nil {
			t.Fatalf("shape %s does not parse: %v\n%s", k, err, r.SQL)
		}
	}
}

func TestWhen_MixedPresenceValueConflict(t *testing.T) {
	src := `-- name: Bad :many
SELECT 1 FROM t
WHERE TRUE
@if-present(mode)
  AND t.mode = :mode
@endif
@when(mode = 'x')
  AND t.extra
@end
;
`
	q := scanOne(t, src)
	diags := CheckLexical(postgres.Profile{}, q)
	if !hasCode(diags, diagnostics.CodeVacuousGuard) {
		t.Fatalf("want SQLETCH110 for mixed presence/value guard, got %+v", diags)
	}
}

// A @when param that also binds in SQL must agree with the literal's
// type (SQLETCH211 on mismatch).
func TestWhen_LiteralTypeAgreement(t *testing.T) {
	q := scanOne(t, whenTemplate)
	int8t := dialect.TypeRef{OID: 20, Name: "int8"}
	textT := dialect.TypeRef{OID: 25, Name: "text"}

	if diags := CheckWhenLiterals(q, postgres.TypeMap{}, map[string]dialect.TypeRef{"min_id": int8t}, false); len(diags) != 0 {
		t.Fatalf("compatible literal flagged: %+v", diags)
	}
	diags := CheckWhenLiterals(q, postgres.TypeMap{}, map[string]dialect.TypeRef{"min_id": textT}, false)
	if len(diags) != 1 || diags[0].Code != diagnostics.CodeParamAgreement {
		t.Fatalf("want one SQLETCH211 for int literal vs text param, got %+v", diags)
	}
	d := diags[0]
	if got := whenTemplate[d.Span.Start:d.Span.End]; got != ":min_id" && got != "min_id" {
		t.Errorf("span covers %q, want the parameter's bind", got)
	}
	for _, want := range []string{"min_id", "text", "string", "integer literal", "premise P1"} {
		if !strings.Contains(d.Message, want) {
			t.Errorf("message lacks %q: %s", want, d.Message)
		}
	}
	if !strings.Contains(d.Hint, "@when(min_id != '…')") || !strings.Contains(d.Hint, "separate control parameter") {
		t.Errorf("hint must show the rewrite: %s", d.Hint)
	}
	// A parameter without a resolved SQL type is a pure control
	// parameter: typed by its literal, nothing to compare.
	if diags := CheckWhenLiterals(q, postgres.TypeMap{}, nil, false); len(diags) != 0 {
		t.Fatalf("pure control parameters flagged: %+v", diags)
	}
}

// The PostgreSQL accept set is pinned OID by OID: string literals with
// the character types and uuid, integer literals with the integer,
// float and numeric types, boolean literals with bool. Everything else
// the TypeMap knows (bytea, json, the time types, every array) and
// every unknown OID (enums included) is refused.
func TestWhen_LiteralTypeAgreement_PostgresSet(t *testing.T) {
	accept := map[template.ValueKind]map[uint32]bool{
		template.ValueString: {18: true, 19: true, 25: true, 1042: true, 1043: true, 2950: true},
		template.ValueInt:    {20: true, 21: true, 23: true, 26: true, 700: true, 701: true, 1700: true},
		template.ValueBool:   {16: true},
	}
	lits := map[template.ValueKind]template.GuardAtom{
		template.ValueString: {Param: "m", Op: "=", Value: "a", Kind: template.ValueString},
		template.ValueInt:    {Param: "m", Op: "=", Value: "1", Kind: template.ValueInt},
		template.ValueBool:   {Param: "m", Op: "=", Value: "true", Kind: template.ValueBool},
	}
	for _, oid := range append(slicesOfOIDs(1, 4000), 16384, 70000) {
		for kind, atom := range lits {
			q := &template.QueryTemplate{GuardAtoms: []template.GuardAtom{atom}}
			diags := CheckWhenLiterals(q, postgres.TypeMap{}, map[string]dialect.TypeRef{"m": {OID: oid, Name: "t"}}, false)
			if got, want := len(diags) == 0, accept[kind][oid]; got != want {
				t.Errorf("oid %d vs %s literal: accepted=%v, want %v", oid, kindName(kind), got, want)
			}
			for _, d := range diags {
				if d.Code != diagnostics.CodeParamAgreement || d.Hint == "" {
					t.Errorf("oid %d: want SQLETCH211 with a hint, got %+v", oid, d)
				}
			}
		}
	}
}

func slicesOfOIDs(from, to uint32) []uint32 {
	var out []uint32
	for oid := from; oid <= to; oid++ {
		out = append(out, oid)
	}
	return out
}

// An integer literal the parameter's Go type cannot hold is a constant
// overflow in the generated guard: refused like a kind mismatch.
func TestWhen_LiteralTypeAgreement_IntegerRange(t *testing.T) {
	for _, tc := range []struct {
		oid    uint32
		value  string
		accept bool
	}{
		{21, "32767", true}, {21, "32768", false}, // int2 → int16
		{23, "2147483647", true}, {23, "2147483648", false}, // int4 → int32
		{26, "4294967295", true}, {26, "4294967296", false}, // oid → uint32
		{20, "9223372036854775807", true},   // int8 → int64
		{700, "9223372036854775807", true},  // float4 → float32
		{1700, "9223372036854775807", true}, // numeric → float64
	} {
		q := &template.QueryTemplate{GuardAtoms: []template.GuardAtom{{Param: "m", Op: "=", Value: tc.value, Kind: template.ValueInt}}}
		diags := CheckWhenLiterals(q, postgres.TypeMap{}, map[string]dialect.TypeRef{"m": {OID: tc.oid, Name: "t"}}, false)
		if got := len(diags) == 0; got != tc.accept {
			t.Errorf("oid %d vs %s: accepted=%v, want %v (%+v)", tc.oid, tc.value, got, tc.accept, diags)
		}
		if !tc.accept && len(diags) == 1 && !strings.Contains(diags[0].Message, "does not fit") {
			t.Errorf("oid %d vs %s: message must name the range: %s", tc.oid, tc.value, diags[0].Message)
		}
	}
}

func TestHaving_R1AndAnchor(t *testing.T) {
	clean := `-- name: H :many
SELECT t.user_id, sum(t.amount) AS total FROM t
GROUP BY t.user_id
HAVING TRUE
@if-present(min_total)
  AND sum(t.amount) >= :min_total
@endif
;
`
	if diags := checkR1(t, clean); len(diags) != 0 {
		t.Fatalf("R1: %+v", diags)
	}
	q := scanOne(t, clean)
	if diags := CheckLexical(postgres.Profile{}, q); len(diags) != 0 {
		t.Fatalf("lexical: %+v", diags)
	}

	unanchored := `-- name: H :many
SELECT t.user_id, sum(t.amount) AS total FROM t
GROUP BY t.user_id
HAVING
@if-present(min_total)
  AND sum(t.amount) >= :min_total
@endif
;
`
	q2 := scanOne(t, unanchored)
	if diags := CheckLexical(postgres.Profile{}, q2); !hasCode(diags, diagnostics.CodeUnanchoredClause) {
		t.Fatalf("want SQLETCH113 for unanchored HAVING, got %+v", diags)
	}

	smuggle := `-- name: H :many
SELECT t.user_id FROM t
GROUP BY t.user_id
HAVING TRUE
@if-present(x)
  AND count(*) > :x; DROP TABLE t
@endif
;
`
	if diags := checkR1(t, smuggle); !hasCode(diags, diagnostics.CodeNodeIncomplete) {
		t.Fatalf("want SQLETCH102 for HAVING smuggling, got %+v", diags)
	}
}

// All shapes of the HAVING template parse, including the minimal one.
func TestHavingShapesParse(t *testing.T) {
	src := `-- name: H :many
SELECT t.user_id, sum(t.amount) AS total FROM t
GROUP BY t.user_id
HAVING TRUE
@if-present(min_total)
  AND sum(t.amount) >= :min_total
@endif
;
`
	q := scanOne(t, src)
	keys, _ := shape.Enumerate(q, 0)
	fe := postgres.Frontend{}
	for _, k := range keys {
		r, err := ast.RenderShape(postgres.Profile{}, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fe.Parse(r.SQL); err != nil {
			t.Fatalf("shape %s: %v\n%s", k, err, r.SQL)
		}
	}
}
