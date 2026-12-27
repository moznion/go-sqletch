package rules

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

const typesTemplate = `-- name: Q :many
SELECT u.id FROM users AS u
WHERE TRUE
@if-present(status)
  AND u.status = :status
@endif
@choose(sort)
@case(a)
ORDER BY u.id ASC
@case(b)
ORDER BY u.id DESC
@end
LIMIT :limit;
`

func TestCheckTypeAgreement(t *testing.T) {
	q := scanOne(t, typesTemplate)
	rs, err := ast.Renderings(postgres.Profile{}, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 {
		t.Fatalf("renderings = %d, want 2", len(rs))
	}

	text := dialect.TypeRef{OID: 25, Name: "text"}
	int8t := dialect.TypeRef{OID: 20, Name: "int8"}
	col := dialect.ColumnDesc{Name: "id", Type: int8t}

	agree := []dialect.Desc{
		{Params: []dialect.TypeRef{text, int8t}, Columns: []dialect.ColumnDesc{col}},
		{Params: []dialect.TypeRef{text, int8t}, Columns: []dialect.ColumnDesc{col}},
	}
	if diags := CheckTypeAgreement(q, rs, agree); len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", diags)
	}
	types, diags := ResolveParamTypes(q, rs, agree)
	if len(diags) != 0 {
		t.Fatalf("resolve diagnostics: %+v", diags)
	}
	if len(types) != 2 || types[0].Name != "status" || types[0].Type.OID != 25 ||
		types[1].Name != "limit" || types[1].Type.OID != 20 {
		t.Fatalf("resolved types = %+v", types)
	}

	// Column disagreement between cases -> SQLETCH210.
	colMismatch := []dialect.Desc{
		{Params: []dialect.TypeRef{text, int8t}, Columns: []dialect.ColumnDesc{col}},
		{Params: []dialect.TypeRef{text, int8t}, Columns: []dialect.ColumnDesc{{Name: "id", Type: text}}},
	}
	if diags := CheckTypeAgreement(q, rs, colMismatch); !hasCode(diags, diagnostics.CodeColumnAgreement) {
		t.Errorf("want SQLETCH210, got %+v", diags)
	}

	// Param type disagreement across renderings -> SQLETCH211.
	paramMismatch := []dialect.Desc{
		{Params: []dialect.TypeRef{text, int8t}, Columns: []dialect.ColumnDesc{col}},
		{Params: []dialect.TypeRef{text, text}, Columns: []dialect.ColumnDesc{col}},
	}
	if diags := CheckTypeAgreement(q, rs, paramMismatch); !hasCode(diags, diagnostics.CodeParamAgreement) {
		t.Errorf("want SQLETCH211, got %+v", diags)
	}

	// Column count disagreement -> SQLETCH210.
	countMismatch := []dialect.Desc{
		{Params: []dialect.TypeRef{text, int8t}, Columns: []dialect.ColumnDesc{col}},
		{Params: []dialect.TypeRef{text, int8t}, Columns: []dialect.ColumnDesc{col, col}},
	}
	if diags := CheckTypeAgreement(q, rs, countMismatch); !hasCode(diags, diagnostics.CodeColumnAgreement) {
		t.Errorf("want SQLETCH210 for count, got %+v", diags)
	}
}

// An interaction rendering is compared with the types the other
// renderings pinned, and never decides one itself.
func TestCheckTypeAgreement_Interactions(t *testing.T) {
	const src = `-- name: Q :many
SELECT u.id FROM users AS u
WHERE u.due < :at
@if-present(org)
  AND (u.org = :org OR u.at < :at)
@endif
;
`
	q := scanOne(t, src)
	rs, err := ast.Renderings(postgres.Profile{}, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 || rs[1].Kind != ast.RenderInteraction {
		t.Fatalf("renderings = %+v, want the maximal one and one interaction", rs)
	}
	int8T, tsT, dateT := dialect.TypeRef{OID: 20, Name: "int8"}, dialect.TypeRef{OID: 1184, Name: "timestamptz"}, dialect.TypeRef{OID: 1082, Name: "date"}
	descs := func(at, id dialect.TypeRef) []dialect.Desc {
		return []dialect.Desc{
			{Params: []dialect.TypeRef{tsT, int8T}, Columns: []dialect.ColumnDesc{{Name: "id", Type: int8T}}},
			{Params: []dialect.TypeRef{at}, Columns: []dialect.ColumnDesc{{Name: "id", Type: id}}},
		}
	}
	if diags := CheckTypeAgreement(q, rs, descs(tsT, int8T)); len(diags) != 0 {
		t.Errorf("agreeing types reported: %+v", diags)
	}
	diags := CheckTypeAgreement(q, rs, descs(dateT, int8T))
	if len(diags) != 1 || diags[0].Code != diagnostics.CodeParamAgreement {
		t.Fatalf("diags = %+v, want one SQLETCH211", diags)
	}
	if got, first := src[diags[0].Span.Start:diags[0].Span.End], strings.Index(src, ":at"); got != ":at" || diags[0].Span.Start != first {
		t.Errorf("span covers %q at %d, want the unguarded :at at %d", got, diags[0].Span.Start, first)
	}
	if diags := CheckTypeAgreement(q, rs, descs(tsT, dateT)); len(diags) != 1 || diags[0].Code != diagnostics.CodeColumnAgreement {
		t.Errorf("diags = %+v, want one SQLETCH210", diags)
	}
	types, diags := ResolveParamTypes(q, rs, descs(dateT, int8T))
	if len(diags) != 0 || len(types) != 2 || types[0].Type.OID != tsT.OID {
		t.Errorf("types = %+v diags = %+v, want :at pinned to timestamptz", types, diags)
	}
}
