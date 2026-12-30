package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

func unknownTableProject(t *testing.T, designated string) map[string]string {
	t.Helper()
	return map[string]string{
		"sqletch.yaml": sqliteDollarYAML + "policies:\n  - name: tenant_scope\n    tables: [" + designated + "]\n" +
			"    predicate: \"{}.tenant_id = :tenant_id\"\n    param:\n      name: tenant_id\n      type: integer\n",
		"db/schema.sql": "CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL);\n" +
			"CREATE VIEW orders_v AS SELECT id, tenant_id FROM orders;\n",
		"queries/q.sql": "-- name: ListOrders :many\nSELECT o.id FROM orders AS o ORDER BY o.id LIMIT 10;\n",
	}
}

// A policy whose `tables:` entry matches no relation of the schema (a
// typo) would leave the real table unscoped without a word. generate
// and check refuse the run with SQLETCH136 at the config file, once.
func TestRun_PolicyDesignatingUnknownTableIsRefused(t *testing.T) {
	for _, mode := range []Mode{ModeGenerate, ModeCheck} {
		cfg := writeOfflineProject(t, unknownTableProject(t, "order"))
		res, err := Run(context.Background(), cfg, mode, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var got []diagnostics.Diagnostic
		for _, d := range res.Diags {
			if d.Code == diagnostics.CodePolicyUnknownTable {
				got = append(got, d)
			}
		}
		if len(got) != 1 {
			t.Fatalf("mode %v: want exactly one SQLETCH136, got %+v", mode, res.Diags)
		}
		if got[0].Span.File != cfg.Path || got[0].Severity != diagnostics.Error {
			t.Errorf("mode %v: want an error at the config path %q, got %+v", mode, cfg.Path, got[0])
		}
		if !strings.Contains(got[0].Hint, `"orders"`) {
			t.Errorf("mode %v: hint should name the near match: %q", mode, got[0].Hint)
		}
		if _, err := os.Stat(filepath.Join(cfg.Dir, "gen", "list_orders.sql.gen.go")); err == nil {
			t.Errorf("mode %v: a refused run must not generate code", mode)
		}
	}
}

// A query that defines a CTE under the misspelled name reads the CTE,
// not a table: the designation stays unknown, in generate and check.
func TestRun_PolicyDesignatingACTENameIsRefused(t *testing.T) {
	for _, mode := range []Mode{ModeGenerate, ModeCheck} {
		p := unknownTableProject(t, "ordrs")
		p["queries/q.sql"] = "-- name: ListOrders :many\nWITH ordrs AS (SELECT id, tenant_id FROM orders)\nSELECT o.id FROM ordrs AS o ORDER BY o.id LIMIT 10;\n"
		cfg := writeOfflineProject(t, p)
		res, err := Run(context.Background(), cfg, mode, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, d := range res.Diags {
			if d.Code == diagnostics.CodePolicyUnknownTable {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("mode %v: want exactly one SQLETCH136, got %+v", mode, res.Diags)
		}
	}
}

// A designated table and a designated view are both relations of the
// schema.
func TestRun_PolicyDesignatingTableAndViewIsAccepted(t *testing.T) {
	cfg := writeOfflineProject(t, unknownTableProject(t, "orders, orders_v"))
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diags) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", res.Diags)
	}
}

// The editor reports the same finding at the config file when the
// committed cache holds the catalog, and nothing when it does not: the
// LSP never opens a database.
func TestOffline_PolicyDesignatingUnknownTable(t *testing.T) {
	cfg := writeOfflineProject(t, unknownTableProject(t, "order"))
	cfgKey := absClean(cfg.Path)

	cold, err := NewOfflineChecker(cfg).Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	if hasCode(cold.Diags[cfgKey], diagnostics.CodePolicyUnknownTable) {
		t.Fatalf("no catalog is committed, nothing can be judged: %+v", cold.Diags[cfgKey])
	}

	// A generate run commits the catalog before it refuses.
	if _, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{}); err != nil {
		t.Fatal(err)
	}
	c := NewOfflineChecker(cfg)
	for range 2 {
		res, err := c.Check(nil)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, d := range res.Diags[cfgKey] {
			if d.Code == diagnostics.CodePolicyUnknownTable {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("want exactly one SQLETCH136 at the config file on every Check, got %+v", res.Diags)
		}
	}
}

// The snapshot does not hold every relation a query can read, so the
// editor, like generate, takes a name that a query of the workspace
// names as known. It judges only when it sees every query: a file that
// does not scan hides its relations, and a name is never reported on
// partial knowledge.
func TestOffline_PolicyDesignatingNameAQueryNames(t *testing.T) {
	cfg := writeOfflineProject(t, unknownTableProject(t, "audit_logs"))
	cfgKey := absClean(cfg.Path)
	// A generate run commits the catalog before it refuses.
	if _, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{}); err != nil {
		t.Fatal(err)
	}
	c := NewOfflineChecker(cfg)
	reading := filepath.Join(cfg.Dir, "queries", "audit.sql")
	for _, step := range []struct {
		name    string
		overlay map[string][]byte
		want    bool
	}{
		{"no query names it", nil, true},
		{"a query reads it", map[string][]byte{reading: []byte("-- name: Audit :many\nSELECT a.id FROM audit_logs AS a ORDER BY a.id LIMIT 10;\n")}, false},
		{"a query writes it", map[string][]byte{reading: []byte("-- name: Purge :exec\nDELETE FROM audit_logs WHERE id = :id;\n")}, false},
		{"a subquery reads it", map[string][]byte{reading: []byte("-- name: Audited :many\nSELECT o.id FROM orders AS o WHERE o.id IN (SELECT a.id FROM audit_logs AS a) ORDER BY o.id LIMIT 10;\n")}, false},
		{"a file does not scan", map[string][]byte{reading: []byte("-- name: Broken :many\nSELECT o.id FROM orders AS o WHERE TRUE\n@if-present(x)\n  AND o.id = :x\n;\n")}, false},
		{"another table is read", map[string][]byte{reading: []byte("-- name: More :many\nSELECT o.tenant_id FROM orders AS o ORDER BY o.id LIMIT 10;\n")}, true},
		{"no query names it again", nil, true},
	} {
		res, err := c.Check(step.overlay)
		if err != nil {
			t.Fatal(err)
		}
		if got := hasCode(res.Diags[cfgKey], diagnostics.CodePolicyUnknownTable); got != step.want {
			t.Errorf("%s: SQLETCH136 reported = %v, want %v\n%+v", step.name, got, step.want, res.Diags)
		}
	}
}
