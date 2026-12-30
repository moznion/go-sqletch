package policy

import (
	"fmt"
	"slices"
	"strings"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// maxNearMatches caps the names an SQLETCH136 hint suggests.
const maxNearMatches = 3

// UnknownDesignations reports every table a policy designates that
// neither the schema snapshot has nor a query of the run names
// (SQLETCH136, design 14 §19). A policy
// designates by name and the weaver has no catalog, so a misspelled
// name scopes nothing and the table it was meant for is read unscoped,
// with no other diagnostic. Like a defect of the declaration itself
// (SQLETCH303) the finding belongs to the config file: one diagnostic
// per (policy, table) at configPath, in declaration order.
//
// It judges the policy set against one snapshot and ALL queries of the
// run, so a caller runs it once beside its resolvedChecks loop, never
// per query. A nil rel (no catalog in hand) reports nothing.
//
// A name is known when any relation of the snapshot shares its "may"
// key (dialect.RelationFolds), whatever its schema: a table, a view (a
// policy may designate one, §16), or a relation only the inheritance
// record names (§17). "may" is the key Policy.designates matches
// queries with, so a name that some server configuration resolves to a
// table is never reported.
//
// The snapshot does not hold every relation a query can read: a
// PostgreSQL foreign table that is no inheritance child, a MySQL table
// of another database. So a name the snapshot lacks is still known when
// a query of the run names it. queried returns the "may" keys of the
// relations the run's queries name (AddQueriedRelations over every
// rendering), or nil when it cannot see all of them, and then nothing
// is reported. It is called at most once, and only when the snapshot
// lacks a designated name; a nil queried reports nothing either.
func UnknownDesignations(pols []Policy, rel *CatalogRelations, queried func() map[string]bool, configPath string) []diagnostics.Diagnostic {
	if rel == nil || len(pols) == 0 {
		return nil
	}
	rel.read()
	may, _ := dialect.RelationFolds(rel.profile)
	span := diagnostics.Span{File: configPath}
	var diags []diagnostics.Diagnostic
	var named map[string]bool
	asked := false
	for i := range pols {
		p := &pols[i]
		seen := map[string]bool{}
		for _, t := range p.Tables {
			k := may(t)
			if seen[k] || len(rel.named[k]) > 0 {
				continue
			}
			seen[k] = true
			if !asked {
				asked = true
				if queried != nil {
					named = queried()
				}
			}
			if named == nil {
				return nil // the queries are not all known: nothing is judged
			}
			if named[k] {
				continue
			}
			d := diagnostics.Errorf(diagnostics.CodePolicyUnknownTable, span,
				"policy %q designates table %q, but the schema has no table or view of that name and no query names it: the policy scopes no query through it, and a misspelled name leaves the intended table unscoped",
				p.Name, t)
			hint := fmt.Sprintf("correct the name in the `tables:` of policy %q, or remove it", p.Name)
			if near := rel.nearNames(k); len(near) > 0 {
				quoted := make([]string, len(near))
				for j, n := range near {
					quoted[j] = fmt.Sprintf("%q", n)
				}
				hint += "; did you mean " + strings.Join(quoted, ", ") + "?"
			}
			diags = append(diags, d.WithHint("%s", hint))
		}
	}
	return diags
}

// AddQueriedRelations adds to keys the "may" key of every relation the
// tree names anywhere, read or written (Tree.DeepTables), whatever its
// schema qualifier: the names Policy.designates is asked about.
//
// An unqualified name that the statement also defines as a CTE is left
// out: it reads the CTE, which is no relation of the database, and the
// CTE's body can read the very table a misspelled designation was meant
// for. The CTE names are compared by "may" and taken from the whole
// statement (cteKeys), not from the scope of the reference: a name is
// rather reported once too often than a misspelling passed.
func AddQueriedRelations(keys map[string]bool, profile dialect.LexerProfile, tree dialect.Tree) {
	may, _ := dialect.RelationFolds(profile)
	ctes := cteKeys(may, tree)
	for _, tr := range tree.DeepTables() {
		if tr.Name == "" {
			continue
		}
		k := may(tr.Name)
		if tr.Schema == "" && ctes[k] {
			continue
		}
		keys[k] = true
	}
}

// maxCTEKeyDepth bounds the walk of cteKeys; no statement that parses
// nests this deep.
const maxCTEKeyDepth = 256

// cteKeys returns the "may" key of every CTE the statement defines
// where the facade shows it: in the WITH list of the statement, of its
// set-operation branches, of the bodies of those CTEs and of FROM
// subqueries, at any depth, and in the WITH list of every nested core
// the facade reports (on PostgreSQL also a subquery in WHERE or HAVING).
//
// Each tree is asked once. Tree.NestedCores already lists the cores of
// every depth, so it is read at the root only and its cores are not
// walked again: walking them would visit a core once per enclosing
// level, which is exponential in the nesting depth.
func cteKeys(may func(string) string, tree dialect.Tree) map[string]bool {
	keys := map[string]bool{}
	if tree == nil {
		return keys
	}
	var walk func(t dialect.Tree, depth int)
	walk = func(t dialect.Tree, depth int) {
		if t == nil || depth > maxCTEKeyDepth {
			return
		}
		for _, c := range t.CTEs() {
			keys[may(c.Name)] = true
			walk(c.Tree, depth+1)
		}
		for _, d := range t.DerivedRels() {
			walk(d.Tree, depth+1)
		}
		for _, br := range t.SetOpBranches() {
			walk(br, depth+1)
		}
	}
	walk(tree, 0)
	for _, core := range tree.NestedCores() {
		for _, c := range core.CTEs() {
			keys[may(c.Name)] = true
		}
	}
	return keys
}

// nearNames lists up to maxNearMatches valid designations of relations
// of the snapshot whose "may" key is within two edits of key, closest
// first, then by name. rel must have been read.
func (rel *CatalogRelations) nearNames(key string) []string {
	may, _ := dialect.RelationFolds(rel.profile)
	type cand struct {
		name string
		dist int
	}
	var cands []cand
	for k, rs := range rel.named {
		d := editDistance(key, k, 2)
		if d > 2 || d >= len(key) {
			continue
		}
		for _, r := range rs {
			// Only a spelling that `tables:` accepts (Validate) and
			// that designates this relation is a suggestion: lower
			// case where the dialect matches the name that way, and
			// nothing where it does not (a PostgreSQL quoted
			// mixed-case table, a name that needs quoting).
			name := dialect.ASCIILower(r.name.Name)
			if !lowerIdentRe.MatchString(name) || may(name) != k {
				continue
			}
			cands = append(cands, cand{name, d})
		}
	}
	// rel.named is a map: the order below is total, so the result does
	// not depend on its iteration order.
	slices.SortFunc(cands, func(a, b cand) int {
		if a.dist != b.dist {
			return a.dist - b.dist
		}
		return strings.Compare(a.name, b.name)
	})
	var out []string
	for _, c := range cands {
		if len(out) > 0 && out[len(out)-1] == c.name {
			continue // the same name in two schemas, or in two cases
		}
		if len(out) == maxNearMatches {
			break
		}
		out = append(out, c.name)
	}
	return out
}

// editDistance is the Levenshtein distance between a and b in bytes,
// or limit+1 as soon as it is known to exceed limit.
func editDistance(a, b string, limit int) int {
	if d := len(a) - len(b); d > limit || -d > limit {
		return limit + 1
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		best := cur[0]
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			best = min(best, cur[j])
		}
		if best > limit {
			return limit + 1
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
