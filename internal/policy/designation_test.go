package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

func designationCatalog(names ...string) *cache.Catalog {
	cat := &cache.Catalog{}
	for i, n := range names {
		cat.Tables = append(cat.Tables, cache.Table{Schema: "public", Name: n, OID: uint32(100 + i)})
	}
	return cat
}

func designating(name string, tables ...string) Policy {
	return Policy{Name: name, Tables: tables, Predicate: "{}.tenant_id = :tenant_id", ParamName: "tenant_id", ParamType: "bigint"}
}

func unknownDesignations(profile dialect.LexerProfile, cat *cache.Catalog, pols ...Policy) []diagnostics.Diagnostic {
	return UnknownDesignations(pols, NewCatalogRelations(profile, cat), "sqletch.yaml")
}

// A policy designates tables by name and the weaver has no catalog: a
// name no relation of the schema carries scopes nothing, silently. It
// is SQLETCH135 at the config path, once per (policy, table).
func TestUnknownDesignations_TypoIsRefused(t *testing.T) {
	cat := designationCatalog("orders", "order_items", "users")
	diags := unknownDesignations(postgres.Profile{}, cat, designating("tenant_scope", "order", "order_items"))
	if len(diags) != 1 {
		t.Fatalf("want exactly one diagnostic, got %+v", diags)
	}
	d := diags[0]
	if d.Code != diagnostics.CodePolicyUnknownTable || d.Severity != diagnostics.Error {
		t.Errorf("want an SQLETCH135 error, got %s (%v)", d.Code, d.Severity)
	}
	if d.Span != (diagnostics.Span{File: "sqletch.yaml"}) {
		t.Errorf("the diagnostic belongs to the config file, got span %+v", d.Span)
	}
	for _, want := range []string{`"tenant_scope"`, `"order"`} {
		if !strings.Contains(d.Message, want) {
			t.Errorf("message lacks %s: %q", want, d.Message)
		}
	}
	if !strings.Contains(d.Hint, `"orders"`) {
		t.Errorf("hint should list the near match: %q", d.Hint)
	}
	if strings.Contains(d.Hint, `"users"`) {
		t.Errorf("hint lists a name that is not near: %q", d.Hint)
	}
}

func TestUnknownDesignations_KnownRelationsPass(t *testing.T) {
	cat := designationCatalog("orders", "orders_v", "orders_mv")
	cat.Tables[1].IsView = true
	cat.Tables[2].IsView = true
	// A foreign table is no entry of Tables; the inheritance record
	// names it as a partition.
	cat.SetInherits(map[cache.RelName][]cache.RelName{
		{Schema: "public", Name: "orders_remote"}: {{Schema: "public", Name: "orders"}},
	})
	if diags := unknownDesignations(postgres.Profile{}, cat,
		designating("tenant_scope", "orders", "orders_v", "orders_mv", "orders_remote")); len(diags) != 0 {
		t.Errorf("unexpected diagnostics: %+v", diags)
	}
}

// The name is compared with the dialect's "may" key: a name that some
// server configuration matches to a table is not reported.
func TestUnknownDesignations_UsesTheDialectsNameComparison(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile dialect.LexerProfile
		table   string
		unknown bool
	}{
		// MySQL: equal under lower_case_table_names=1.
		{"mysql case variant", mysql.Profile{}, "Orders", false},
		{"sqlite case variant", sqlite.Profile{}, "ORDERS", false},
		// PostgreSQL: "Orders" is another relation than orders.
		{"postgres quoted mixed case", postgres.Profile{}, "Orders", true},
		{"postgres exact", postgres.Profile{}, "orders", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diags := unknownDesignations(tc.profile, designationCatalog(tc.table), designating("tenant_scope", "orders"))
			if got := len(diags) == 1 && diags[0].Code == diagnostics.CodePolicyUnknownTable; got != tc.unknown {
				t.Errorf("reported = %t, want %t: %+v", got, tc.unknown, diags)
			}
		})
	}
}

// Without a catalog nothing is judged, and without policies the
// snapshot's relations are not read.
func TestUnknownDesignations_SkippedWithoutCatalogOrPolicies(t *testing.T) {
	if diags := UnknownDesignations([]Policy{designating("tenant_scope", "nope")}, nil, "sqletch.yaml"); len(diags) != 0 {
		t.Errorf("no catalog: unexpected diagnostics %+v", diags)
	}
	rel := NewCatalogRelations(postgres.Profile{}, designationCatalog("orders"))
	if diags := UnknownDesignations(nil, rel, "sqletch.yaml"); len(diags) != 0 {
		t.Errorf("no policies: unexpected diagnostics %+v", diags)
	}
	if rel.Computed() {
		t.Error("no policy is declared, but the relations were read")
	}
}

// Policy declaration order, then the order of `tables:`; a name listed
// twice is reported once; near matches are sorted and capped.
func TestUnknownDesignations_Deterministic(t *testing.T) {
	cat := designationCatalog("item_d", "item_c", "item_b", "item_a", "orders")
	pols := []Policy{
		designating("b_scope", "itemz", "orders", "itemz"),
		designating("a_scope", "missing_entirely"),
	}
	var first []diagnostics.Diagnostic
	for range 5 {
		diags := unknownDesignations(postgres.Profile{}, cat, pols...)
		if len(diags) != 2 {
			t.Fatalf("want two diagnostics, got %+v", diags)
		}
		if first == nil {
			first = diags
			continue
		}
		for i := range diags {
			if diags[i] != first[i] {
				t.Fatalf("output differs between runs:\n%+v\n%+v", first[i], diags[i])
			}
		}
	}
	if !strings.Contains(first[0].Message, "b_scope") || !strings.Contains(first[1].Message, "a_scope") {
		t.Errorf("diagnostics are not in declaration order: %+v", first)
	}
	if !strings.Contains(first[0].Hint, `"item_a", "item_b", "item_c"`) || strings.Contains(first[0].Hint, "item_d") {
		t.Errorf("near matches must be sorted and capped at three: %q", first[0].Hint)
	}
	if strings.Contains(first[1].Hint, "did you mean") {
		t.Errorf("no near match exists, the hint must not suggest one: %q", first[1].Hint)
	}
}
