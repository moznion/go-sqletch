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

// UnknownDesignations reports every table a policy designates that the
// schema snapshot does not have (SQLETCH136, design 14 §19). A policy
// designates by name and the weaver has no catalog, so a misspelled
// name scopes nothing and the table it was meant for is read unscoped,
// with no other diagnostic. Like a defect of the declaration itself
// (SQLETCH303) the finding belongs to the config file: one diagnostic
// per (policy, table) at configPath, in declaration order.
//
// It judges the policy set against one snapshot, so a caller runs it
// once per snapshot (pipeline.Run once per run; the OfflineChecker once
// per catalog it loads), never per query. A nil rel (no catalog in
// hand) reports nothing.
//
// A name is known when any relation of the snapshot shares its "may"
// key (dialect.RelationFolds), whatever its schema: a table, a view (a
// policy may designate one, §16), or a relation only the inheritance
// record names (§17). "may" is the key Policy.designates matches
// queries with, so a name that some server configuration resolves to a
// table is never reported.
func UnknownDesignations(pols []Policy, rel *CatalogRelations, configPath string) []diagnostics.Diagnostic {
	if rel == nil || len(pols) == 0 {
		return nil
	}
	rel.read()
	may, _ := dialect.RelationFolds(rel.profile)
	span := diagnostics.Span{File: configPath}
	var diags []diagnostics.Diagnostic
	for i := range pols {
		p := &pols[i]
		seen := map[string]bool{}
		for _, t := range p.Tables {
			k := may(t)
			if seen[k] || len(rel.named[k]) > 0 {
				continue
			}
			seen[k] = true
			d := diagnostics.Errorf(diagnostics.CodePolicyUnknownTable, span,
				"policy %q designates table %q, but the schema has no table or view of that name: the policy scopes no query through it, and a misspelled name leaves the intended table unscoped",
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

// nearNames lists up to maxNearMatches relation names of the snapshot
// whose "may" key is within two edits of key, closest first, then by
// name. rel must have been read.
func (rel *CatalogRelations) nearNames(key string) []string {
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
			cands = append(cands, cand{r.name.Name, d})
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
			continue // the same name in two schemas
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
