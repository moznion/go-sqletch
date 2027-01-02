package cli

import (
	"context"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// R2: every @choose projection case has the result columns of the
// others. The generated row struct has one field type, so a case of
// another type would fail in Scan at run time. PostgreSQL is covered in
// internal/e2e; here are the dialects whose types come partly from
// annotations.
func TestColumnAgreement_AnnotatedDialects(t *testing.T) {
	const noAgreement = diagnostics.Code("")
	for _, tc := range []struct {
		name, dialect, query string
		want                 diagnostics.Code
	}{
		{"columns of two types", "sqlite",
			"SELECT @choose(c) @case(a) i.id @case(b) i.name @end AS v FROM items AS i LIMIT 1;", diagnostics.CodeColumnAgreement},
		{"@default of another type", "sqlite",
			"SELECT @choose(c) @case(a) i.id @default i.name @end AS v FROM items AS i LIMIT 1;", diagnostics.CodeColumnAgreement},
		{"names differ without an alias", "sqlite",
			"SELECT @choose(c) @case(a) i.id @case(b) i.rowid + 1 @end FROM items AS i LIMIT 1;", diagnostics.CodeUnsupportedType},
		{"annotated expression against another column type", "sqlite",
			"-- @column v: integer\nSELECT @choose(c) @case(a) i.id + 1 @case(b) i.name @end AS v FROM items AS i LIMIT 1;", diagnostics.CodeColumnAgreement},
		{"an expression without an annotation in a later case", "sqlite",
			"SELECT @choose(c) @case(a) i.id @case(b) i.id + 1 @end AS v FROM items AS i LIMIT 1;", diagnostics.CodeUnsupportedType},
		{"one type", "sqlite",
			"-- @column v: integer\nSELECT @choose(c) @case(a) i.id @case(b) i.id + 1 @end AS v FROM items AS i LIMIT 1;", noAgreement},
		// Both scan into a string.
		{"two SQL types of one Go type", "mysql",
			"SELECT @choose(c) @case(a) i.name @case(b) i.note @end AS v FROM items AS i LIMIT 1;", noAgreement},
		{"columns of two types", "mysql",
			"SELECT @choose(c) @case(a) i.id @case(b) i.name @end AS v FROM items AS i LIMIT 1;", diagnostics.CodeColumnAgreement},
		{"one type", "mysql",
			"-- @column v: bigint\nSELECT @choose(c) @case(a) i.id @case(b) i.id + 1 @end AS v FROM items AS i LIMIT 1;", noAgreement},
	} {
		t.Run(tc.dialect+"/"+tc.name, func(t *testing.T) {
			head, body := "-- name: Q :many\n", tc.query
			res, err := Run(context.Background(), whenProject(t, tc.dialect, head+body+"\n"), ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == noAgreement {
				if diagnostics.HasErrors(res.Diags) {
					t.Fatalf("diagnostics = %+v, want none", res.Diags)
				}
				return
			}
			n := 0
			for _, d := range res.Diags {
				if d.Code == tc.want {
					n++
				}
			}
			if n != 1 {
				t.Errorf("diagnostics = %+v, want one %s", res.Diags, tc.want)
			}
		})
	}
}

// A template that does not lex cannot be rendered either. The scanner's
// diagnostic is the answer, not an internal error.
func TestRun_LexErrorIsADiagnostic(t *testing.T) {
	const other = "-- name: Other :many\nSELECT i.id FROM items AS i LIMIT 1;\n"
	for name, tc := range map[string][2]string{
		"unterminated string":        {"sqlite", "-- name: Q :many\nSELECT i.id FROM items AS i WHERE i.name = 'x LIMIT 1;\n"},
		"unterminated comment":       {"sqlite", "-- name: Q :many\nSELECT i.id FROM items AS i /* x LIMIT 1;\n"},
		"executable comment (MySQL)": {"mysql", "-- name: Q :many\nSELECT i.id FROM items AS i /*! WHERE i.id = 1 */ LIMIT 1;\n"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, mode := range []Mode{ModeGenerate, ModeCheck} {
				res, err := Run(context.Background(), whenProject(t, tc[0], other+tc[1]), mode, RunOptions{})
				if err != nil {
					t.Fatalf("mode %v: %v, want a diagnostic", mode, err)
				}
				if !hasCode(res.Diags, diagnostics.CodeConstructGrammar) {
					t.Errorf("mode %v: diagnostics = %+v, want SQLETCH001", mode, res.Diags)
				}
			}
		})
	}
}

// A config entry for a query that no target defines does nothing.
func TestRun_ConfigNamesAnUnknownQuery(t *testing.T) {
	const query = "-- name: Q :many\nSELECT i.id FROM items AS i LIMIT 1;\n"
	cfg := whenProject(t, "sqlite", query)
	yes := true
	cfg.Overrides = append(cfg.Overrides, config.Override{Query: "Qq", Column: "id", Nullable: &yes}, config.Override{Query: "Qq", Column: "name", Nullable: &yes}, config.Override{Query: "Q", Column: "id", Nullable: &yes})
	res := mustGenerate(t, cfg)
	if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodeOverrideUnknownColumn ||
		res.Diags[0].Severity != diagnostics.Warning || res.Diags[0].Span.File != cfg.Path {
		t.Errorf("diagnostics = %+v, want one SQLETCH312 warning at %s", res.Diags, cfg.Path)
	}

	cfg = whenProject(t, "sqlite", query)
	cfg.Expansion.Queries = []string{"Qq"}
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diags) != 1 || res.Diags[0].Span.File != cfg.Path {
		t.Errorf("diagnostics = %+v, want one at %s", res.Diags, cfg.Path)
	}
}
