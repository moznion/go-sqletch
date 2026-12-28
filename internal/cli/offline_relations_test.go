package cli

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// The relations read from a snapshot serve every Check while the
// snapshot stays; a rewritten catalog is read again, and its new
// inheritance edge is judged.
func TestOfflineChecker_RelationsFollowTheSnapshot(t *testing.T) {
	cfg := writeRelationsProject(t, true, relationsQuery)
	commitRelationsCache(t, cfg, relationsCatalog(3))
	path := cfg.Abs("queries/notes.sql")
	c := NewOfflineChecker(cfg)

	check := func(wantRefused bool) {
		t.Helper()
		res, err := c.Check(nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := hasCode(res.Diags[path], diagnostics.CodePolicyViewRead); got != wantRefused {
			t.Fatalf("SQLETCH134 reported = %t, want %t: %+v", got, wantRefused, res.Diags[path])
		}
	}
	check(false)
	first := c.catMemo.rel
	if first == nil || !first.Computed() {
		t.Fatalf("a policy check ran against the snapshot, so its relations must have been read: %v", first)
	}
	check(false)
	if c.catMemo.rel != first {
		t.Error("the snapshot did not change, but its relations were read again")
	}

	// A generate run against a database where notes now inherits from
	// the designated table.
	commitRelationsCache(t, cfg, relationsCatalog(3, "orders"))
	check(true)
	if c.catMemo.rel == first {
		t.Error("the catalog was rewritten, but the relations of the old snapshot were kept")
	}
	second := c.catMemo.rel
	check(true)
	if c.catMemo.rel != second {
		t.Error("the second snapshot did not change, but its relations were read again")
	}
}

// Without policies nothing reads the inheritance closure, while the
// catalog still serves the other checks and a policy annotation is still
// judged.
func TestOfflineChecker_NoPoliciesLeavesRelationsUnread(t *testing.T) {
	// Only the catalog knows that both relations have an id, and the
	// opt-out names a policy nobody declared.
	const src = "-- name: ListNotes :many\n-- @policy-optout: tenant_scope (no such policy)\nSELECT n.id FROM notes AS n JOIN orders AS o ON o.id = n.id WHERE id > 0;\n"
	cfg := writeRelationsProject(t, false, src)
	commitRelationsCache(t, cfg, relationsCatalog(3, "orders"))
	path := cfg.Abs("queries/notes.sql")
	c := NewOfflineChecker(cfg)

	res, err := c.Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !hasCode(res.Diags[path], diagnostics.CodePolicyBadOptOut) {
		t.Fatalf("an opt-out of an undeclared policy must still be SQLETCH126: %+v", res.Diags[path])
	}
	if !hasCode(res.Diags[path], diagnostics.CodeAmbiguousRef) {
		t.Fatalf("the catalog must still serve the resolution pass: %+v", res.Diags[path])
	}
	if hasCode(res.Diags[path], diagnostics.CodePolicyViewRead) {
		t.Fatalf("no policy is declared, nothing can be SQLETCH134: %+v", res.Diags[path])
	}
	rel := c.catMemo.rel
	if rel == nil || rel.Catalog() == nil {
		t.Fatal("the catalog-dependent pass ran, so the snapshot must be held")
	}
	if rel.Computed() {
		t.Error("no policy is declared, but the inheritance closure was computed")
	}
}
