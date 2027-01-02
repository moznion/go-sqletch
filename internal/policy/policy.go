// Package policy implements cross-query policy weaving (design 14,
// spec §"Cross-Query Policies"): a boolean predicate declared once in
// sqletch.yaml, woven after the P1 scan and before rendering into
// every query that touches a designated table. Everything downstream
// of the weave sees an ordinary template — the woven conjunct is
// unconditional skeleton text with the empty guard set.
package policy

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// Placeholder is the relation-reference marker in a policy predicate:
// the weaver substitutes it with the designated relation's name as
// spelled in the target query (its alias if present, else the table
// name).
const Placeholder = "{}"

// Policy is one compiled policy. The cli layer builds it from
// config.Policy; Validate checks the policy-intrinsic invariants once
// per run.
type Policy struct {
	Name      string
	Tables    []string // bare lowercase identifiers
	Predicate string   // may contain Placeholder and :param refs
	ParamName string   // "" = paramless policy
	ParamType string   // "" = untyped (Tier 1 infers; Tier 2 requires)
	// Kinds are the statement kinds the policy applies to. Empty =
	// select, update, delete (every kind a row filter can scope).
	Kinds []dialect.StmtKind
	// RequireAnnotation makes an applicable query without a
	// `-- @policy-apply` or `-- @policy-optout` for this policy a
	// SQLETCH127 (design 14 §12). It is an acknowledgment
	// requirement, never a switch: weaving is unaffected either way.
	RequireAnnotation bool
}

// bind returns the predicate with the relation name in place of every
// Placeholder, and whether it has one. In a string literal `{}` is text of
// the predicate's own (PostgreSQL writes an empty array or jsonb object as
// '{}'): substituting there would change what the predicate compares. A
// double-quoted string of MySQL is such a literal. A comment is not: `{}`
// there counts, so it keeps the conjunct in the ON clause of an outer join.
func (p *Policy) bind(profile dialect.LexerProfile, name string) (string, bool) {
	src := []byte(p.Predicate)
	var b strings.Builder
	found := false
	from := 0 // start of the text not yet written
	write := func(to int) {
		seg := p.Predicate[from:to]
		found = found || strings.Contains(seg, Placeholder)
		b.WriteString(strings.ReplaceAll(seg, Placeholder, name))
		from = to
	}
	for pos := 0; pos < len(src); {
		tok, err := profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			break // Validate refuses a predicate that does not lex
		}
		if tok.Kind == dialect.KindString {
			write(tok.Start)
			b.WriteString(p.Predicate[tok.Start:tok.End])
			from = tok.End
		}
		pos = tok.End
	}
	write(len(src))
	return b.String(), found
}

// hasPlaceholder reports whether the predicate has a Placeholder outside
// its string literals.
func (p *Policy) hasPlaceholder(profile dialect.LexerProfile) bool {
	_, ok := p.bind(profile, "")
	return ok
}

// appliesTo reports whether the policy covers the statement kind.
func (p *Policy) appliesTo(k dialect.StmtKind) bool {
	if len(p.Kinds) == 0 {
		return k == dialect.StmtSelect || k == dialect.StmtUpdate || k == dialect.StmtDelete
	}
	for _, pk := range p.Kinds {
		if pk == k {
			return true
		}
	}
	return false
}

// governsReads reports whether the policy governs a designated table that
// a statement of kind k reads without writing it (design 14 §D6). A read
// inside an UPDATE/DELETE decides which rows are written, so either
// covered kind is enough: the statement's own, or select. applies_to has
// no insert, so an INSERT … SELECT body's reads answer to select alone.
func (p *Policy) governsReads(k dialect.StmtKind) bool {
	switch k {
	case dialect.StmtInsert, dialect.StmtUpdate, dialect.StmtDelete:
		return p.appliesTo(k) || p.appliesTo(dialect.StmtSelect)
	}
	return p.appliesTo(k)
}

// designates reports whether the table name, as the engine resolves it,
// can be a table the policy designates. may is the profile's "may"
// relation key (dialect.RelationFolds): equal whenever ANY server
// configuration could resolve the two names to one table — MySQL's
// utf8mb3_general_ci lowercasing (`İTEMS` reads `items` under
// lower_case_table_names=1), SQLite's ASCII-only fold, PostgreSQL's
// identity over already-folded facade names. Never a Go Unicode fold:
// strings.EqualFold missed `İTEMS` (an undesignated, unscoped read) and
// joined names no engine joins (`ITEMſ`, the Kelvin sign).
func (p *Policy) designates(may func(string) string, table string) bool {
	key := may(table)
	for _, t := range p.Tables {
		if may(t) == key {
			return true
		}
	}
	return false
}

// bareIdentRe is the §11.3 restriction: names bound to Placeholder
// must need no dialect quoting.
var bareIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// unquotedFoldChanges reports whether the bound name, substituted
// UNQUOTED (§11.3: no quoting facility), would name a different
// identifier than the relation it was bound from. On a dialect that
// folds unquoted identifiers and compares case-sensitively (PostgreSQL:
// the profile does not implement dialect.CaseInsensitiveIdents, and its
// facade reports quoted names case-preserved), a name not already in
// folded form — e.g. the alias `"A"` — becomes `a` once unquoted and
// can bind to another relation in scope (security finding F7, CWE-178;
// owner decision 2026-10-21: fail closed, no quoting). PostgreSQL
// downcases an unquoted identifier over ASCII only (PG 16: `É` names the
// alias `"É"`), so the key is dialect.ASCIILower, never strings.ToLower,
// which claimed `"É"` folds to `é`. Both callers refuse a non-bare
// (non-ASCII) name first anyway. Case-insensitive dialects (MySQL,
// SQLite) resolve both spellings to the same relation: never refused.
func unquotedFoldChanges(profile dialect.LexerProfile, name string) bool {
	if p, ok := profile.(dialect.CaseInsensitiveIdents); ok && p.CaseInsensitiveIdents() {
		return false
	}
	return dialect.ASCIILower(name) != name
}

// foldChangeWhy states the rule and its rationale for a bound name
// unquotedFoldChanges rejects; shared by SQLETCH125 and SQLETCH124.
func foldChangeWhy(name string) string {
	return fmt.Sprintf("the name bound to the predicate placeholder (%q) is a quoted mixed-case identifier; the conjunct substitutes it unquoted, and PostgreSQL folds an unquoted identifier to lower case (%q), which can name a different relation and leave this table unscoped", name, dialect.ASCIILower(name))
}

// foldChangeHint is the compliant rewrite for foldChangeWhy.
const foldChangeHint = "use a lower-case unquoted alias for the designated table (e.g. `FROM orders AS o`); sqletch never quotes the bound name (design 14 §11.3)"

// joinAliasWhy states the rule and its rationale for a designated
// occurrence inside an aliased join group (dialect.RelRef.JoinAliasHidden,
// design 14 §11.11); shared by SQLETCH125 and SQLETCH124. Every woven
// position for such an occurrence is judged the same way, even an ON
// inside the group where the name is visible: one rule for both passes,
// failing closed.
func joinAliasWhy(table, name string) string {
	return fmt.Sprintf("table %q sits inside a parenthesized join group with its own alias (`(… JOIN …) AS alias`, on SQLite also `(table) AS alias`), which hides the name %q bound to the predicate placeholder; outside the group the conjunct's reference resolves to another relation of that name (one in the same FROM clause, or one of an enclosing query when this is a correlated subquery or LATERAL subquery) — leaving this table unscoped — or fails", table, name)
}

// joinAliasHint is the compliant rewrite for joinAliasWhy.
const joinAliasHint = "drop the join group's alias and qualify columns with the inner relations' own aliases (SQLite: `FROM orders AS o` in place of `FROM (orders) AS o`)"

// columnAliasWhy states why no conjunct can be proved to scope a
// designated occurrence whose columns a column alias list renames
// (dialect.RelRef.ColumnAliases, JoinColumnsRenamed; design 14 §11.12),
// or "" when there is no such list; shared by SQLETCH125 and SQLETCH124.
// It holds for a predicate without a `{}` too, whose bare column name
// goes through the same list. A list that keeps the policy's column is
// refused as well: the names a table really has are in the catalog, which
// neither pass reads.
func columnAliasWhy(r dialect.RelRef) string {
	switch {
	case len(r.ColumnAliases) > 0:
		return fmt.Sprintf("table %q has a column alias list (`%s AS %s(…)`), which renames its columns in order, so the predicate's column name may name another column", r.Table, r.Table, r.Alias)
	case r.JoinColumnsRenamed:
		return fmt.Sprintf("table %q sits inside a join group whose alias has a column alias list (`(… JOIN …) AS alias(…)`), which renames its columns in order, so the predicate's column name may name another column", r.Table)
	}
	return ""
}

// columnAliasHint is the compliant rewrite for columnAliasWhy. A join
// group's alias is refused without a list too (joinAliasWhy), so there the
// whole alias goes, not only its list.
func columnAliasHint(r dialect.RelRef) string {
	if r.JoinAliasHidden {
		return "drop the join group's alias and every column alias list, qualify columns with the inner relations' own aliases, and rename the columns in the select list (e.g. `SELECT o.id AS order_id FROM (orders AS o JOIN users AS u ON …)`)"
	}
	return "drop the column alias list and rename the columns in the select list (e.g. `SELECT o.id AS order_id FROM orders AS o`)"
}

// lowerIdentRe is the shape required of policy names, table names,
// and the parameter name in the config.
var lowerIdentRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// KindNames maps applies_to config strings to statement kinds.
var KindNames = map[string]dialect.StmtKind{
	"select": dialect.StmtSelect,
	"update": dialect.StmtUpdate,
	"delete": dialect.StmtDelete,
}

// Validate checks policy-intrinsic invariants: identifier shapes,
// parameter references, and — via the dialect frontend — that the
// predicate parses as exactly one complete boolean expression.
// Diagnostics carry SQLETCH303 against the config path (design 14 §D4:
// a defect in the policy itself is the config's fault, reported once).
func Validate(profile dialect.LexerProfile, fe dialect.Frontend, pols []Policy, configPath string) []diagnostics.Diagnostic {
	span := diagnostics.Span{File: configPath}
	var diags []diagnostics.Diagnostic
	bad := func(format string, args ...any) {
		diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyInvalid, span, format, args...))
	}
	seen := map[string]bool{}
	for i, p := range pols {
		id := p.Name
		if id == "" {
			id = fmt.Sprintf("policies[%d]", i)
		}
		if !lowerIdentRe.MatchString(p.Name) {
			bad("%s: policy name must be a snake_case identifier ([a-z][a-z0-9_]*)", id)
		}
		if seen[p.Name] {
			bad("%s: duplicate policy name", id)
		}
		seen[p.Name] = true
		if len(p.Tables) == 0 {
			bad("%s: a policy needs at least one designated table", id)
		}
		for _, t := range p.Tables {
			if !lowerIdentRe.MatchString(t) {
				bad("%s: designated table %q must be a bare lowercase identifier", id, t)
			}
		}
		if strings.TrimSpace(p.Predicate) == "" {
			bad("%s: a policy needs a predicate", id)
			continue
		}
		if p.ParamName != "" && !lowerIdentRe.MatchString(p.ParamName) {
			bad("%s: parameter name %q must be a snake_case identifier", id, p.ParamName)
		}
		diags = append(diags, validatePredicate(profile, fe, &p, id, span)...)
	}
	return diags
}

// validatePredicate checks the predicate's parameter references and
// probes it as one complete boolean node, exactly like an @if-present
// conjunct body (R1's discipline applied to config text).
func validatePredicate(profile dialect.LexerProfile, fe dialect.Frontend, p *Policy, id string, span diagnostics.Span) []diagnostics.Diagnostic {
	var diags []diagnostics.Diagnostic
	bad := func(format string, args ...any) {
		diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyInvalid, span, format, args...))
	}

	// Bind the placeholder to a probe name so the predicate lexes and
	// parses as it will after substitution.
	bound, _ := p.bind(profile, "sqletch_probe_t")

	// An engine placeholder is numbered together with the query's own
	// binds and would take one of their values.
	if text := positionalParam(profile, bound); text != "" {
		bad("%s: positional parameter %q is not allowed in the predicate; declare the policy's `param` and write it as :name", id, text)
		return diags
	}

	// Every :param in the predicate must be the declared parameter —
	// the config declares exactly one — and a declared parameter must
	// actually appear (a missing reference is a typo, and on Tier 2 it
	// would leave an untypable bind).
	refs := paramRefs(profile, bound)
	for _, r := range refs {
		if p.ParamName == "" || r != p.ParamName {
			bad("%s: predicate references :%s, but the policy declares %s",
				id, r, describeParam(p.ParamName))
			return diags
		}
	}
	if p.ParamName != "" && len(refs) == 0 {
		bad("%s: declared parameter %q never appears in the predicate", id, p.ParamName)
	}

	// The probe wraps the predicate in parentheses, so unbalanced
	// input could escape the wrapper — the same lexer-level
	// precondition rules.CheckR1 enforces for fragment bodies.
	if !balancedParens(profile, bound) {
		bad("%s: predicate is not one complete boolean expression: unbalanced parentheses", id)
		return diags
	}
	rewritten := rewriteParams(profile, bound)
	if err := fe.ProbeExpr(rewritten); err != nil {
		bad("%s: predicate is not one complete boolean expression: %s", id, probeMsg(err))
		return diags
	}

	// The predicate may reference ONLY the designated relation (via {})
	// and its own :params (spec §Cross-Query Policies). ProbeExpr already
	// rejects a top-level FROM, but a subquery reading ANOTHER relation
	// hides its FROM inside a sublink — invisible to Weave (which analyzes
	// the unwoven template) and to Enforce (which analyzes the woven one),
	// so that read would ship completely unscoped. Parse the wrapped
	// predicate and reject if it introduces ANY relation (audit-12 M9). A
	// FROM-less scalar subquery introduces no relation and stays valid.
	tree, err := parsePredicate(fe, rewritten)
	if err != nil {
		bad("%s: cannot tell which relations the predicate reads: %s", id, probeMsg(err))
		return diags
	}
	if names := relationNames(profile, tree); len(names) > 0 {
		bad("%s: predicate may reference only the designated relation (via {}) and its own parameters, but it reads relation %q", id, names[0])
	}
	return diags
}

// parsePredicate parses a predicate whose placeholder and parameters are
// already rewritten, in a FROM-less SELECT.
func parsePredicate(fe dialect.Frontend, rewritten string) (dialect.Tree, error) {
	return fe.Parse("SELECT 1 WHERE (" + rewritten + "\n)")
}

// ShadowedTableFunctions reports the policies whose predicate calls a
// table-valued function of the engine (dialect.TableFunctions) by a name
// that a relation of the snapshot carries: the engine then reads that
// relation, which Validate, without a catalog, took for the function. Like
// UnknownDesignations it judges the policy set once per run, and a nil rel
// reports nothing.
func ShadowedTableFunctions(profile dialect.LexerProfile, fe dialect.Frontend, pols []Policy, rel *CatalogRelations, configPath string) []diagnostics.Diagnostic {
	if rel == nil {
		return nil
	}
	may, _ := dialect.RelationFolds(profile)
	var diags []diagnostics.Diagnostic
	for i := range pols {
		p := &pols[i]
		tree, err := parsePredicate(fe, rewriteParams(profile, strings.ReplaceAll(p.Predicate, Placeholder, "sqletch_probe_t")))
		if err != nil {
			continue // Validate reported it
		}
		for _, tr := range tree.DeepTables() {
			if !tr.Call {
				continue
			}
			rel.read()
			if len(rel.named[may(tr.Name)]) > 0 {
				diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyInvalid, diagnostics.Span{File: configPath},
					"%s: predicate calls the table-valued function %q, but the schema has a relation of that name, and the engine reads the relation: a predicate may reference only the designated relation (via {}) and its own parameters", p.Name, tr.Name).
					WithHint("rename the relation %q, or write the predicate without the function", tr.Name))
				break
			}
		}
	}
	return diags
}

// relationNames returns the sorted, de-duplicated base-table names the
// tree references anywhere (subqueries included). A name in function form
// (dialect.TableRef.Call) is left out when it is one of the engine's own
// table-valued functions (`IN (SELECT value FROM json_each(:ids))`); any
// other can be a virtual table's. The predicate is
// wrapped in a FROM-less SELECT, so any name here comes from a subquery
// the predicate introduced.
func relationNames(profile dialect.LexerProfile, tree dialect.Tree) []string {
	seen := map[string]bool{}
	var out []string
	for _, tr := range tree.DeepTables() {
		if tr.Name == "" || seen[tr.Name] || tr.Call && tr.Schema == "" && dialect.IsTableFunction(profile, tr.Name) {
			continue
		}
		seen[tr.Name] = true
		out = append(out, tr.Name)
	}
	sort.Strings(out)
	return out
}

// balancedParens reports whether the text's parentheses are balanced
// and the depth never goes negative.
func balancedParens(profile dialect.LexerProfile, body string) bool {
	src := []byte(body)
	depth, pos := 0, 0
	for {
		tok, err := profile.NextToken(src, pos)
		if err != nil {
			return false
		}
		if tok.Kind == dialect.KindEOF {
			return depth == 0
		}
		switch tok.Kind {
		case dialect.KindLParen:
			depth++
		case dialect.KindRParen:
			depth--
			if depth < 0 {
				return false
			}
		}
		pos = tok.End
	}
}

func describeParam(name string) string {
	if name == "" {
		return "no parameter"
	}
	return fmt.Sprintf("parameter %q", name)
}

// paramRefs returns the distinct :param names of body in first-
// occurrence order.
func paramRefs(profile dialect.LexerProfile, body string) []string {
	src := []byte(body)
	var out []string
	seen := map[string]bool{}
	pos := 0
	for {
		tok, err := profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return out
		}
		if tok.Kind == dialect.KindParamRef {
			name := tok.Text[1:]
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
		pos = tok.End
	}
}

// positionalParam returns the first engine placeholder of the text ($1,
// ?, and SQLite's ?1, $x, @x, :1), or "".
func positionalParam(profile dialect.LexerProfile, body string) string {
	src := []byte(body)
	for pos := 0; ; {
		tok, err := profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return ""
		}
		if tok.Kind == dialect.KindPositionalParam {
			return tok.Text
		}
		pos = tok.End
	}
}

// rewriteParams replaces :name refs with the dialect's placeholders so
// probe inputs are valid dialect SQL (the same discipline as
// rules.rewriteParams; duplicated because rules will grow a dependency
// on this package for enforcement, not the reverse).
func rewriteParams(profile dialect.LexerProfile, body string) string {
	question := dialect.StyleOf(profile) == dialect.PlaceholderQuestion
	src := []byte(body)
	var b strings.Builder
	pos, n := 0, 0
	for {
		tok, err := profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			b.Write(src[pos:])
			return b.String()
		}
		if tok.Kind == dialect.KindParamRef {
			b.Write(src[pos:tok.Start])
			if question {
				b.WriteByte('?')
			} else {
				n++
				fmt.Fprintf(&b, "$%d", n)
			}
			pos = tok.End
			continue
		}
		b.Write(src[pos:tok.End])
		pos = tok.End
	}
}

func probeMsg(err error) string {
	if pe, ok := err.(*dialect.ParseError); ok {
		return pe.Msg
	}
	return err.Error()
}
