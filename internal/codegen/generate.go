package codegen

import (
	"fmt"
	"go/format"
	"go/token"
	"go/types"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

const runtimeImport = "github.com/moznion/go-sqletch/runtime"

// optionalImport is the Option[T] package generated code represents
// absence with: None instead of a nil pointer, for guarded parameters,
// nullable result columns, and :maybe-one results alike.
const optionalImport = "github.com/moznion/go-optional"

// sqletchImport is the module-root package holding Omittable[T], the
// presence-guard type (design 20): omission is a query-shape concept,
// distinct from the SQL NULL that optional.Option[T] spells.
const sqletchImport = "github.com/moznion/go-sqletch"

const pgxImport = "github.com/jackc/pgx/v5"

// QueryInput is everything codegen needs for one query, produced by
// the earlier pipeline phases.
type QueryInput struct {
	Q          *template.QueryTemplate
	Frags      []runtime.Frag
	ParamTypes map[string]dialect.TypeRef // pinned types (premise P1)
	Columns    []dialect.ColumnDesc       // maximal Describe result
	Nullable   []bool                     // per column (P5)
	// NullableParams holds the parameters rules.DeriveNullableParams
	// found writing only nullable columns (design 20 §3): their values
	// become optional.Option[T], None binding SQL NULL.
	NullableParams map[string]bool
	// PolicyParamTypes holds, per parameter name, the type that each
	// policy woven into the query declares for it, in policy order.
	// ParamTypes has one type per name, so policies that share a name
	// must agree on it (design 14: SQLETCH310 otherwise).
	PolicyParamTypes map[string][]PolicyParamType
	// ExpandedShapes, when non-nil, switches the query to strict static
	// expansion: keys are canonical shape-key strings, precomputed by
	// the pipeline via runtime.Compose. The function dispatches by
	// lookup instead of composing.
	ExpandedShapes map[string]runtime.Expanded
}

// PolicyParamType is the type one policy declares for its parameter.
type PolicyParamType struct {
	Policy  string
	SQLType string // as the config spells it
	Type    dialect.TypeRef
	Known   bool // the dialect has a type of that name; Type is zero if not
}

// policyTypeConflict returns the first policy woven into this query that
// declares for the parameter a type with another Go type than bound, the
// one its single argument has. That policy's predicate would compare its
// column with a value of a type it did not declare.
func (g *queryGen) policyTypeConflict(name, bound string) (PolicyParamType, bool) {
	for _, pt := range g.in.PolicyParamTypes[name] {
		if !pt.Known {
			return pt, true
		}
		if ref, ok, _ := g.resolveType(pt.Type); !ok || ref.Name != bound {
			return pt, true
		}
	}
	return PolicyParamType{}, false
}

type Options struct {
	Package string
	// TreeCaps bounds @filter-tree values; zero fields fall back to
	// runtime.DefaultTreeCaps.
	TreeCaps runtime.TreeCaps
	// Style is the dialect's placeholder style; it selects the driver
	// flavor of the generated code (StyleDollar → pgx, StyleQuestion →
	// database/sql) and the composition entry points.
	Style runtime.Style
	// DefaultTimeout is query_timeout.default (design 23): the deadline
	// of every method whose query has no `-- @timeout`. 0 = none.
	DefaultTimeout time.Duration
	// Explain selects the EXPLAIN vocabulary of the generated
	// Explain<Query> methods (design 22). Zero means "derive from
	// Style", which is only unambiguous for StyleDollar (PostgreSQL):
	// MySQL and SQLite share StyleQuestion, so they must say which.
	Explain runtime.ExplainDialect
}

// Generate emits the full package: db.gen.go, querier.gen.go, and one
// <query>.sql.gen.go per query — every emitted name ends in ".gen.go"
// so generated files are recognizable by name, not only by the
// "Code generated" header. Returns file contents keyed by base name;
// any diagnostics mean the emission is incomplete and must not be
// written.
func Generate(opts Options, tm dialect.TypeMap, queries []QueryInput) (map[string][]byte, []diagnostics.Diagnostic) {
	files, diags, _ := generatePackage(opts, tm, queries)
	return files, diags
}

// generatePackage is Generate plus the package's name registry: every
// package-level identifier that was claimed for the emitted files. The
// registry is what turns two constructs producing one name into
// SQLETCH310 instead of a package that does not compile, so a test
// compares it with the identifiers the generated Go really declares.
func generatePackage(opts Options, tm dialect.TypeMap, queries []QueryInput) (map[string][]byte, []diagnostics.Diagnostic, map[string]bool) {
	files := map[string][]byte{}
	var diags []diagnostics.Diagnostic

	sorted := append([]QueryInput(nil), queries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Q.Name < sorted[j].Q.Name })

	caps := opts.TreeCaps
	if caps.MaxNodes == 0 {
		caps.MaxNodes = runtime.DefaultTreeCaps.MaxNodes
	}
	if caps.MaxDepth == 0 {
		caps.MaxDepth = runtime.DefaultTreeCaps.MaxDepth
	}

	explainDialect, err := resolveExplainDialect(opts)
	if err != nil {
		return nil, []diagnostics.Diagnostic{diagnostics.Errorf(diagnostics.CodeNameCollision,
			diagnostics.Span{}, "internal: %v", err)}, nil
	}

	typeNames := map[string]string{}        // generated type name -> query
	fileStems := map[string]string{}        // generated file stem -> query
	policyTypes := map[string]*policyType{} // named type -> policy parameter
	enums := map[string]*enumType{}         // Go type name -> enum (design 26)
	pkgConsts := map[string]string{}        // @choose/@order-by constant -> query
	var querier []string
	var shapeSpaces []string // rendered ShapeSpace entries, in query order
	sigImports := map[string]bool{}

	// Every query Foo also declares ExplainFoo on *Queries (design 22); a
	// query literally named ExplainFoo would declare it a second time.
	queryNames := map[string]bool{}
	headerSpans := map[string]diagnostics.Span{} // query -> its header
	for _, in := range sorted {
		queryNames[in.Q.Name] = true
		headerSpans[in.Q.Name] = in.Q.HeaderSpan
	}
	for _, in := range sorted {
		if strings.HasPrefix(in.Q.Name, "Explain") && queryNames[strings.TrimPrefix(in.Q.Name, "Explain")] {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeNameCollision, in.Q.HeaderSpan,
				"query %q collides with the generated %s method of query %q; rename one",
				in.Q.Name, in.Q.Name, strings.TrimPrefix(in.Q.Name, "Explain")).
				WithHint("every query Foo also generates ExplainFoo, so no query may be named Explain<another query>"))
		}
	}

	for _, in := range sorted {
		g := &queryGen{in: in, tm: tm, enums: enums, pkgConsts: pkgConsts, pkg: opts.Package, caps: caps, style: opts.Style,
			defTimeout: opts.DefaultTimeout, sigImports: map[string]bool{}}
		src, sig, ds := g.emit(typeNames, policyTypes)
		for imp := range g.sigImports {
			sigImports[imp] = true
		}
		diags = append(diags, ds...)
		if len(ds) > 0 {
			continue
		}
		// Distinct query names can share a file stem (UserID / UserId);
		// without this the later query would silently overwrite the
		// earlier one's file.
		stem := pascalToSnake(in.Q.Name)
		if prev, ok := fileStems[stem]; ok {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeNameCollision, in.Q.HeaderSpan,
				"query %q and %q both generate %s.sql.gen.go; rename one so the file names differ",
				prev, in.Q.Name, stem))
			continue
		}
		fileStems[stem] = in.Q.Name
		files[stem+".sql.gen.go"] = src
		querier = append(querier, sig)
		shapeSpaces = append(shapeSpaces, shapeSpaceEntry(in.Q, opts.Style))
	}

	// A policy type is declared once for the package, so a per-query
	// claimType cannot see it; the cross-check runs here, after every
	// query has claimed its own names (sorted for determinism).
	for _, tn := range sortedKeys(policyTypes) {
		if q, ok := typeNames[tn]; ok {
			pt := policyTypes[tn]
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeNameCollision, pt.span,
				"generated type %q collides between query %s and policy parameter %q; rename one",
				tn, q, pt.param))
		}
	}

	enumConsts, enumDiags := checkEnumNames(enums, typeNames, policyTypes, pkgConsts)
	diags = append(diags, enumDiags...)

	if !diagnostics.HasErrors(diags) {
		// hookTree is only emitted for packages that actually have a
		// @filter-tree query; emitting it always would leave an unused
		// unexported method for every other package to trip a linter on.
		treeHook := ""
		if anyFilterTree(sorted) {
			treeHook = treeHookFunc
		}
		space := shapeSpaceVar(shapeSpaces)
		switch explainDialect {
		case runtime.ExplainMySQL:
			files["db.gen.go"] = []byte(dbFileQuestion(opts.Package, []string{"strings"}, treeHook+explainHelperMySQL+checkSQLModeMySQL, space))
		case runtime.ExplainSQLite:
			files["db.gen.go"] = []byte(dbFileQuestion(opts.Package, nil, treeHook+explainHelperSQLite, space))
		default:
			files["db.gen.go"] = []byte(dbFile(opts.Package, treeHook+explainHelperPostgres, space))
		}
		files["querier.gen.go"] = []byte(querierFile(opts.Package, querier, sigImports))
		if len(policyTypes) > 0 {
			files["policy.gen.go"] = []byte(policyFile(opts.Package, policyTypes))
		}
		if len(enums) > 0 {
			files["enums.gen.go"] = []byte(enumsFile(opts.Package, enums, enumConsts))
		}
	}

	claimed := map[string]bool{}
	for n := range generatedPkgNames {
		claimed[n] = true
	}
	for n := range typeNames {
		claimed[n] = true
	}
	for n := range policyTypes {
		claimed[n] = true
	}
	for n := range enums {
		claimed[n] = true
	}
	for _, names := range enumConsts {
		for _, n := range names {
			claimed[n] = true
		}
	}
	return files, append(diags, formatFiles(files)...), claimed
}

// resolveExplainDialect pins the Explain<Query> vocabulary to the
// placeholder style: a mismatch would emit EXPLAIN syntax the driver's
// engine does not speak.
func resolveExplainDialect(opts Options) (runtime.ExplainDialect, error) {
	d := opts.Explain
	if d == 0 {
		if opts.Style != runtime.StyleDollar {
			return 0, fmt.Errorf("codegen.Options.Explain is required for the question placeholder style (MySQL and SQLite share it)")
		}
		d = runtime.ExplainPostgres
	}
	wantDollar := d == runtime.ExplainPostgres
	switch {
	case d != runtime.ExplainPostgres && d != runtime.ExplainMySQL && d != runtime.ExplainSQLite:
		return 0, fmt.Errorf("unknown explain dialect %v", d)
	case wantDollar != (opts.Style == runtime.StyleDollar):
		return 0, fmt.Errorf("explain dialect %v does not match placeholder style %d", d, opts.Style)
	}
	return d, nil
}

// formatFiles gofmts each generated file in place and reports the ones
// that do not parse. It walks sorted names because the diagnostics it
// emits carry no span: they would otherwise come out in map order, and
// diagnostics.Sort cannot separate entries that share (file, offset,
// code). Determinism is not conditional on the output being valid.
func formatFiles(files map[string][]byte) []diagnostics.Diagnostic {
	var diags []diagnostics.Diagnostic
	for _, name := range sortedKeys(files) {
		formatted, err := format.Source(files[name])
		if err != nil {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeNameCollision,
				diagnostics.Span{}, "internal: generated %s does not gofmt: %v", name, err))
			continue
		}
		files[name] = formatted
	}
	return diags
}

type queryGen struct {
	// sigImports are the imports the query's *signature* needs, as
	// opposed to its body: required arguments put types into the
	// signature, and querier.go repeats those signatures.
	sigImports map[string]bool
	in         QueryInput
	tm         dialect.TypeMap
	// enums is the package's enum set (design 26), shared by every
	// query; resolveType registers into it.
	enums map[string]*enumType
	// pkgConsts records the package-level constants the query declares
	// (@choose / @order-by keys) -> query, so enum constants can be
	// checked against them.
	pkgConsts  map[string]string
	pkg        string
	caps       runtime.TreeCaps
	defTimeout time.Duration
	style      runtime.Style
	imports    map[string]bool
	b          strings.Builder
}

type chooseMeta struct {
	c        *template.Choose
	enumName string
	numNamed int
}

type orderMeta struct {
	o        *template.OrderBy
	typeName string
	// chainName is the block's typed key chain (design 27); its
	// constructor is "New" + chainName, its per-key functions are
	// named by orderChainFunc.
	chainName string
}

// field is one generated struct field. optElem, when non-empty, marks
// a nullable result column: typ is optional.Option[optElem] and the
// scan path goes through a *optElem temporary (see writeFunc).
type field struct{ name, typ, comment, optElem string }

func (g *queryGen) emit(typeNames map[string]string, policyTypes map[string]*policyType) ([]byte, string, []diagnostics.Diagnostic) {
	var diags []diagnostics.Diagnostic
	q := g.in.Q
	g.imports = map[string]bool{"context": true, runtimeImport: true}

	fail := func(code diagnostics.Code, span diagnostics.Span, format string, args ...any) {
		diags = append(diags, diagnostics.Errorf(code, span, format, args...))
	}
	claimType := func(name string) {
		if generatedPkgNames[name] {
			fail(diagnostics.CodeInvalidColumnIdentifier, q.HeaderSpan,
				"query %s generates the name %q, which the generated package already declares at package level; rename the query (or its @choose/@order-by/@predicate parameter)", q.Name, name)
			return
		}
		if prev, ok := typeNames[name]; ok {
			if prev == q.Name {
				fail(diagnostics.CodeNameCollision, q.HeaderSpan,
					"query %s generates the package-level name %q more than once; rename the @choose/@order-by/@filter-tree parameter, @case, @key or @predicate that produces it", q.Name, name)
				return
			}
			fail(diagnostics.CodeNameCollision, q.HeaderSpan,
				"generated name %q collides between queries %s and %s", name, prev, q.Name)
			return
		}
		typeNames[name] = q.Name
	}
	// A @choose case and an @order-by key are package-level constants,
	// in the one identifier space of the types and constructors above:
	// they go through the same registry, so a constant named like a
	// tree type (or any other claimed name) is a diagnostic whichever
	// is declared first. pkgConsts keeps the constants apart for the
	// enum check's wording.
	claimConst := func(name string) {
		claimType(name)
		if typeNames[name] == q.Name {
			g.pkgConsts[name] = q.Name
		}
	}

	// A query becomes a method on *Queries; a name that lands on one of
	// the fixed methods declares that method twice and does not compile.
	if queriesMethodNames[q.Name] {
		fail(diagnostics.CodeInvalidColumnIdentifier, q.HeaderSpan,
			"query %q would generate a method that collides with the generated %q method on *Queries; rename the query", q.Name, q.Name)
	}

	// The query's fragment (or shape) table is a package-level variable
	// too. With an unexported query name a construct can produce the
	// same identifier (query pick, @filter-tree(frags)).
	claimType(g.tableVar())

	// ---- choose / order-by / filter-tree / @in metadata ------------------
	var chooses []chooseMeta
	var orders []orderMeta
	var filter *template.FilterTree
	var ins []*template.InExpr
	inParams := map[string]bool{}
	for _, it := range q.Items {
		switch c := it.(type) {
		case *template.Choose:
			cm := chooseMeta{c: c, enumName: q.Name + GoName(c.Param), numNamed: len(c.Cases)}
			claimType(cm.enumName)
			if c.Default != nil {
				claimConst(cm.enumName + "Default")
			}
			for _, cs := range c.Cases {
				claimConst(cm.enumName + GoName(cs.Name))
			}
			chooses = append(chooses, cm)
		case *template.OrderBy:
			om := orderMeta{o: c, typeName: q.Name + GoName(c.Param) + "Key",
				chainName: q.Name + GoName(c.Param) + "Order"}
			claimType(om.typeName)
			claimType(om.chainName)
			claimType("New" + om.chainName)
			// Two keys of one Go name are reported once, at the second
			// key; claiming their constants and functions would report
			// the same names again at the query header.
			if ds := orderChainFuncDiags(c); len(ds) > 0 {
				diags = append(diags, ds...)
			} else {
				for _, k := range c.Keys {
					claimConst(q.Name + GoName(c.Param) + GoName(k.Name) + "Asc")
					claimConst(q.Name + GoName(c.Param) + GoName(k.Name) + "Desc")
				}
				for _, k := range c.Keys {
					claimType(orderChainFunc(q.Name+GoName(c.Param), k.Name))
				}
			}
			orders = append(orders, om)
		case *template.InExpr:
			ins = append(ins, c)
			inParams[c.Param] = true
		case *template.FilterTree:
			filter = c
			claimType(filterTypeName(q.Name, c))
			claimType(q.Name + "Unscoped")
			for _, pr := range c.Predicates {
				claimType(q.Name + GoName(pr.Name))
			}
		}
	}

	// ---- params struct ---------------------------------------------------
	paramsName := q.Name + "Params"
	claimType(paramsName)
	var paramFields []field
	// Values the caller must not be able to omit. They leave the params
	// struct and become arguments; see requiredArg.
	var requiredArgs []requiredArg
	fieldNames := map[string]string{}
	claimField := func(goName, src string) bool {
		if prev, ok := fieldNames[goName]; ok {
			fail(diagnostics.CodeNameCollision, q.HeaderSpan,
				"params field %q generated for both %q and %q; rename one", goName, prev, src)
			return false
		}
		fieldNames[goName] = src
		return true
	}
	for _, name := range q.ParamOrder {
		p := q.Params[name]
		if filter != nil && name == filter.Param {
			continue // the tree field is appended below
		}
		if filterOnlyParam(p) {
			continue // predicate constructor argument, not a field
		}
		var typ, comment, typImport string
		tr, ok := g.in.ParamTypes[name]
		switch {
		case ok:
			goType, tok, eds := g.resolveType(tr)
			diags = append(diags, eds...)
			if len(eds) > 0 {
				continue
			}
			if !tok {
				fail(diagnostics.CodeUnsupportedType, paramSpanOf(q, name),
					"no Go mapping for type %s (oid %d) of parameter %q; add an explicit cast to a supported type", tr.Name, tr.OID, name)
				continue
			}
			if pt, conflict := g.policyTypeConflict(name, goType.Name); conflict {
				fail(diagnostics.CodeNameCollision, paramSpanOf(q, name),
					"policy %q declares parameter %q as %s, but query %s binds it as %s (Go type %s) for another policy; align the policies' declared types or rename a parameter",
					pt.Policy, name, pt.SQLType, q.Name, tr.Name, goType.Name)
				continue
			}
			g.addImport(goType.Import)
			typImport = goType.Import
			typ = goType.Name
			if g.style == runtime.StyleQuestion && inParams[name] {
				// The annotation gives the ELEMENT type on expanding
				// dialects; the parameter is a slice of it.
				typ = "[]" + typ
				comment = " // @in list; empty matches nothing"
			}
			if g.nullableParam(name) {
				typ = "optional.Option[" + typ + "]"
				comment = " // None binds NULL"
				g.addImport(optionalImport)
			}
			if p.Optional {
				typ = "sqletch.Omittable[" + typ + "]"
				if comment == " // None binds NULL" {
					comment = " // zero value omits the guarded fragment(s); None binds NULL"
				} else {
					comment = " // zero value omits the guarded fragment(s)"
				}
				g.addImport(sqletchImport)
			}
		default:
			// A parameter the oracle never saw: legal only as a pure
			// @when control parameter, typed by its literal (R9).
			litType, isControl := valueAtomGoType(q, name)
			if !isControl {
				fail(diagnostics.CodeUnsupportedType, paramSpanOf(q, name),
					"parameter %q has no resolved type (oracle did not see it)", name)
				continue
			}
			typ = litType
			comment = " // @when control parameter"
		}
		if p.Policy != "" {
			// A policy wove this parameter in; the query author never
			// wrote it. Making it a required argument is what keeps the
			// scoping guarantee from evaporating at the Go boundary: a
			// params-struct field omitted from a keyed literal compiles
			// and sends the zero value, so the woven predicate silently
			// matches nothing instead of scoping the read.
			//
			// The argument's type is a distinct named type declared once
			// for the package (policy.gen.go), shared by every query the
			// policy touches: two same-typed policy arguments cannot be
			// swapped at a call site, because the wrong order is a type
			// mismatch. The named type never reaches the driver — the
			// bind site converts back to the underlying type.
			tn := GoName(name)
			if generatedPkgNames[tn] {
				// db.gen.go / querier.gen.go declare these package-level
				// names (types, New, the And/Or combinators, ShapeSpace);
				// the collision would otherwise surface as generated code
				// that does not compile in the user's module.
				fail(diagnostics.CodeInvalidColumnIdentifier, paramSpanOf(q, name),
					"policy parameter %q would generate type %q, which the generated package already declares at package level; rename the parameter", name, tn)
				continue
			}
			if pt, ok := policyTypes[tn]; ok {
				if pt.underlying != typ || pt.param != name {
					fail(diagnostics.CodeNameCollision, paramSpanOf(q, name),
						"policy type %q is %s for parameter %q of query %s but %s for parameter %q of query %s; align the policies' declared types or rename a parameter",
						tn, pt.underlying, pt.param, pt.query, typ, name, q.Name)
					continue
				}
				pt.policies[p.Policy] = true
			} else {
				policyTypes[tn] = &policyType{
					underlying: typ,
					imp:        typImport,
					param:      name,
					policies:   map[string]bool{p.Policy: true},
					query:      q.Name,
					span:       paramSpanOf(q, name),
				}
			}
			requiredArgs = append(requiredArgs, requiredArg{
				name:  argIdent(name, q.Name),
				typ:   tn,
				expr:  convertExpr(typ, argIdent(name, q.Name)),
				doc:   fmt.Sprintf("policy %s", p.Policy),
				param: name,
			})
			continue
		}
		goName := GoName(name)
		if claimField(goName, name) {
			paramFields = append(paramFields, field{name: goName, typ: typ, comment: comment})
		}
	}
	for _, cm := range chooses {
		goName := GoName(cm.c.Param)
		if claimField(goName, "@choose("+cm.c.Param+")") {
			comment := " // required: zero value is an error"
			if cm.c.Default != nil {
				comment = " // zero value selects @default"
			}
			paramFields = append(paramFields, field{name: goName, typ: cm.enumName, comment: comment})
		}
	}
	for _, om := range orders {
		goName := GoName(om.o.Param)
		if claimField(goName, "@order-by("+om.o.Param+")") {
			comment := " // key sequence; empty = @default"
			if om.o.Default == nil {
				comment = " // key sequence; empty omits ORDER BY"
			}
			paramFields = append(paramFields, field{name: goName, typ: "[]" + om.typeName, comment: comment})
		}
	}
	if filter != nil {
		if filter.Required {
			// `!` says the caller must decide: a scope or an explicit
			// Unscoped(). As an argument, "decide" is not something the
			// compiler lets them skip.
			requiredArgs = append(requiredArgs, requiredArg{
				name:  argIdent(filter.Param, q.Name),
				typ:   filterTypeName(q.Name, filter),
				expr:  argIdent(filter.Param, q.Name),
				doc:   "@filter-tree!; " + q.Name + "Unscoped() opts out",
				param: filter.Param,
			})
		} else {
			goName := GoName(filter.Param)
			if claimField(goName, "@filter-tree("+filter.Param+")") {
				paramFields = append(paramFields, field{name: goName, typ: filterTypeName(q.Name, filter), comment: " // zero value renders TRUE"})
			}
		}
	}

	// ---- required-argument name gate -------------------------------------
	// The required arguments (policy-woven params and/or a @filter-tree!
	// tree) become positional parameters of the generated method, between
	// the fixed `ctx` and `arg`. argIdent gives each a Go name, but it is
	// a many-to-one fold: a reserved/import/frags collision is escaped by
	// a fixed "Arg" suffix, so two DIFFERENT template params can land on
	// the SAME name — e.g. :ctx (reserved -> ctxArg) and :ctx_arg
	// (-> ctxArg). The method would then declare two parameters of the
	// same name, which is a Go compile error, while nothing downstream
	// notices. The type-name space is gated above (policyTypes /
	// generatedPkgNames); this closes the argument-name space. The fixed
	// receiver+signature identifiers (ctx/arg/q) are seeded so a fold onto
	// one of them is caught too (argIdent already suffixes them away, so
	// this is defensive).
	argOwner := map[string]string{}
	fixedSigNames := map[string]bool{"ctx": true, "arg": true, "q": true, "opts": true}
	for _, ra := range requiredArgs {
		if fixedSigNames[ra.name] {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeInvalidColumnIdentifier, paramSpanOf(q, ra.param),
				"required argument %q of query %s generates the method parameter name %q, which collides with a fixed method identifier (ctx/arg/q); rename the parameter",
				ra.param, q.Name, ra.name).
				WithHint("rename %q so its generated argument name differs from the method's ctx/arg/q identifiers", ra.param))
			continue
		}
		if prev, ok := argOwner[ra.name]; ok {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeInvalidColumnIdentifier, paramSpanOf(q, ra.param),
				"required arguments %q and %q of query %s both generate the method parameter name %q; two parameters cannot share a name, so the generated method would not compile — rename one",
				prev, ra.param, q.Name, ra.name).
				WithHint("rename %q or %q so their generated argument names differ", prev, ra.param))
			continue
		}
		argOwner[ra.name] = ra.param
	}

	// ---- row struct ------------------------------------------------------
	rowName := q.Name + "Row"
	hasRows := q.Annotation == template.AnnotationOne || q.Annotation == template.AnnotationMaybeOne ||
		q.Annotation == template.AnnotationMany
	var rowFields []field
	if hasRows {
		claimType(rowName)
		colNames := map[string]string{}
		for i, col := range g.in.Columns {
			goType, ok, eds := g.resolveType(col.Type)
			diags = append(diags, eds...)
			if len(eds) > 0 {
				continue
			}
			if !ok {
				fail(diagnostics.CodeUnsupportedType, q.HeaderSpan,
					"no Go mapping for type %s (oid %d) of result column %q; add an explicit cast to a supported type",
					col.Type.Name, col.Type.OID, col.Name)
				continue
			}
			g.addImport(goType.Import)
			typ, optElem := goType.Name, ""
			if i < len(g.in.Nullable) && g.in.Nullable[i] {
				typ, optElem = "optional.Option["+goType.Name+"]", goType.Name
				g.addImport(optionalImport)
			}
			goName := GoName(col.Name)
			// The column name comes from the oracle (a Describe column or a
			// quoted alias), which — unlike every param/predicate name,
			// gated by snakeRe at scan time — is unconstrained. If it does
			// not map to a valid Go identifier, emitting it verbatim would
			// at best fail gofmt with no span and at worst splice arbitrary
			// text into the generated struct/scan target. It must also be
			// EXPORTED: a struct field the consumer reads from another
			// package is unreachable otherwise (a column whose first rune
			// has no upper-case form — CJK, Hebrew, a leading '_' — maps to
			// a valid but unexported identifier). Refuse both here.
			if !token.IsIdentifier(goName) || !token.IsExported(goName) {
				fail(diagnostics.CodeInvalidColumnIdentifier, q.HeaderSpan,
					"result column %q maps to Go identifier %q, which is not a valid exported field name; give it an `AS` alias (or a `-- @column` name) that is a valid exported Go identifier",
					col.Name, goName)
				continue
			}
			if prev, dup := colNames[goName]; dup {
				fail(diagnostics.CodeNameCollision, q.HeaderSpan,
					"row field %q generated for both columns %q and %q; alias one differently", goName, prev, col.Name)
				continue
			}
			colNames[goName] = col.Name
			rowFields = append(rowFields, field{name: goName, typ: typ, optElem: optElem})
		}
	}

	if diagnostics.HasErrors(diags) {
		return nil, "", diags
	}

	// ---- render ----------------------------------------------------------
	// Imports must be complete before the header is written: the
	// choose/order error paths use fmt, the observer's exec clock uses
	// time in every method body, and :maybe-one's no-row branch needs
	// the Option package plus the driver's no-rows sentinel.
	if len(chooses) > 0 || len(orders) > 0 {
		g.imports["fmt"] = true
	}
	g.imports["time"] = true
	if q.Annotation == template.AnnotationMaybeOne {
		g.addImport(optionalImport)
		g.sigImports[optionalImport] = true
		g.imports["errors"] = true
		if g.style == runtime.StyleQuestion {
			g.imports["database/sql"] = true
		} else {
			g.addImport(pgxImport)
		}
	}
	w := &g.b
	fmt.Fprintf(w, "// Code generated by sqletch. DO NOT EDIT.\n\npackage %s\n\n", g.pkg)
	g.writeImports(w)

	for _, cm := range chooses {
		fmt.Fprintf(w, "type %s int\n\nconst (\n", cm.enumName)
		if cm.c.Default != nil {
			fmt.Fprintf(w, "\t%sDefault %s = iota\n", cm.enumName, cm.enumName)
		} else {
			fmt.Fprintf(w, "\t_ %s = iota // zero value is invalid: no @default declared\n", cm.enumName)
		}
		for _, cs := range cm.c.Cases {
			fmt.Fprintf(w, "\t%s%s\n", cm.enumName, GoName(cs.Name))
		}
		fmt.Fprint(w, ")\n\n")
	}
	for _, om := range orders {
		prefix := q.Name + GoName(om.o.Param)
		fmt.Fprintf(w, "type %s int\n\nconst (\n", om.typeName)
		for i, k := range om.o.Keys {
			fmt.Fprintf(w, "\t%s%sAsc %s = %d\n", prefix, GoName(k.Name), om.typeName, i*2)
			fmt.Fprintf(w, "\t%s%sDesc %s = %d\n", prefix, GoName(k.Name), om.typeName, i*2+1)
		}
		fmt.Fprint(w, ")\n\n")
		writeOrderChain(w, om, prefix)
	}

	fmt.Fprintf(w, "type %s struct {\n", paramsName)
	for _, f := range paramFields {
		fmt.Fprintf(w, "\t%s %s%s\n", f.name, f.typ, f.comment)
	}
	fmt.Fprint(w, "}\n\n")

	if hasRows {
		fmt.Fprintf(w, "type %s struct {\n", rowName)
		for _, f := range rowFields {
			fmt.Fprintf(w, "\t%s %s\n", f.name, f.typ)
		}
		fmt.Fprint(w, "}\n\n")
	}

	if g.in.ExpandedShapes != nil {
		g.writeShapesVar(w)
	} else {
		g.writeFragsVar(w)
	}
	if filter != nil {
		g.writeFilterConstructors(w, filter, &diags)
		if diagnostics.HasErrors(diags) {
			return nil, "", diags
		}
	}
	sig := g.writeFunc(w, paramsName, rowName, chooses, orders, filter, ins, rowFields, requiredArgs)
	g.writeExplainFunc(w, paramsName, chooses, orders, filter, ins, requiredArgs)

	return []byte(g.b.String()), sig, diags
}

// requiredArg is a value the caller cannot be allowed to omit: a
// policy-woven parameter or the tree of a `@filter-tree!`. Both become
// arguments of the generated method rather than params-struct fields,
// because Go has no way to make a struct field mandatory — a keyed
// composite literal that leaves one out compiles and yields the zero
// value. For a scoping value that is the difference between "the query
// refused to run" and "the query ran unscoped", so the omission has to
// be a compile error instead.
//
// Note the residual: an argument can still be given an explicit zero
// (`nil`, `""`). Passing one is a deliberate act rather than an
// oversight, and the tree keeps its ErrFilterRequired check for it.
type requiredArg struct {
	name  string // Go identifier in the signature
	typ   string // Go type
	expr  string // how the body refers to it
	doc   string // why it is required, for the signature comment
	param string // template parameter name
}

// policyType is the distinct named Go type generated for one
// policy-woven parameter. Policies guarantee the predicate's presence,
// never its argument's correctness; the named type closes the residual
// a plain `int64` leaves open — two same-typed policy arguments swapped
// at a call site. One type per parameter name, shared by every query
// (and every policy) that binds it, so the value stays passable across
// call sites; parameters agreeing on the name but not the Go type are
// a name collision, never a silent second type.
type policyType struct {
	underlying string          // Go type the name wraps
	imp        string          // import the underlying type needs ("" = none)
	param      string          // template parameter name
	policies   map[string]bool // policies that wove it, for the doc comment
	query      string          // first registering query, for diagnostics
	span       diagnostics.Span
}

// convertExpr spells the conversion of ident back to the underlying
// type at the bind site, so the driver never sees the named type.
func convertExpr(typ, ident string) string {
	if strings.HasPrefix(typ, "*") {
		// *T(x) would parse as *(T(x)).
		return "(" + typ + ")(" + ident + ")"
	}
	return typ + "(" + ident + ")"
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// policyFile emits policy.gen.go: the named types of every policy-woven
// parameter, in sorted order.
func policyFile(pkg string, types map[string]*policyType) string {
	var b strings.Builder
	fmt.Fprintf(&b, "// Code generated by sqletch. DO NOT EDIT.\n\npackage %s\n\n", pkg)
	imports := map[string]bool{}
	for _, pt := range types {
		if pt.imp != "" {
			imports[pt.imp] = true
		}
	}
	if len(imports) > 0 {
		fmt.Fprint(&b, "import (\n")
		for _, imp := range sortedKeys(imports) {
			fmt.Fprintf(&b, "\t%q\n", imp)
		}
		fmt.Fprint(&b, ")\n\n")
	}
	for _, tn := range sortedKeys(types) {
		pt := types[tn]
		pols := sortedKeys(pt.policies)
		label := "policy " + pols[0]
		if len(pols) > 1 {
			label = "policies " + strings.Join(pols, ", ")
		}
		fmt.Fprintf(&b, "// %s is the %q argument woven by %s.\n", tn, pt.param, commentText(label))
		fmt.Fprint(&b, "// A distinct type keeps same-typed policy arguments from being\n")
		fmt.Fprintf(&b, "// swapped at a call site; construct it explicitly: %s(v).\n", tn)
		fmt.Fprintf(&b, "type %s %s\n\n", tn, pt.underlying)
	}
	return b.String()
}

// reservedLocal matches an indexed local writeFunc emits (ord0, oseq1,
// nul2, …); a required argument spelled the same way would redeclare or
// shadow it in the query method's body.
var reservedLocal = regexp.MustCompile(`^(?:ord|oseq|nul)[0-9]+$`)

// generatedPkgNames are the package-level identifiers db.gen.go and
// querier.gen.go always declare, independent of any query: the DBTX /
// Queries / Querier types, the New constructor, the And / Or predicate
// combinators, and the ShapeSpace registry. A user-derived generated
// name (a query's Params/Row/enum/order/predicate/Unscoped name, or a
// policy parameter's named type) landing on one of them produces a
// package that redeclares the identifier and does not compile; refuse it
// with SQLETCH307.
var generatedPkgNames = map[string]bool{
	"DBTX": true, "Queries": true, "Querier": true, "New": true,
	"And": true, "Or": true, "filterTreeOf": true, "filterTrees": true, "ShapeSpace": true,
}

// queriesMethodNames are the methods every generated *Queries carries
// besides the per-query methods themselves (the union over dialects and
// features, so the gate is independent of style and whether a
// @filter-tree query is present). A query whose name lands on one of
// them declares a second method of the same name on *Queries — which
// does not compile. headerRe admits lowercase query names too, so the
// unexported helpers are reserved as well.
var queriesMethodNames = map[string]bool{
	"WithTx": true, "OnQuery": true, "SetObserver": true, "Cache": true,
	"hook": true, "hookTree": true, "observeExec": true,
	"observeReject": true, "observeExecResult": true, "observeExecTree": true,
	"explain": true, "explainTx": true,
	"CheckSQLMode": true,
}

// importPkgIdents are the package identifiers a generated query body may
// reference by selector (runtime.ShapeKey, time.Now, optional.Some, …).
// A required argument spelled like one of them shadows the import in the
// method body, so the body's selector resolves to the argument and the
// generated code does not compile. The set is the union over every
// dialect/annotation so argIdent stays independent of which imports a
// particular query happens to pull in.
var importPkgIdents = map[string]bool{
	"context": true, "runtime": true, "fmt": true, "time": true,
	"optional": true, "errors": true, "sql": true, "pgx": true,
	"sqletch": true,
}

// argIdent names a required argument. A required argument shares the
// query method's outermost scope with every local writeFunc declares AND
// with the package-level identifiers the body names — imports and the
// per-query <query>Frags / <query>Shapes table — so any collision would
// produce generated Go that fails to compile (or silently clobbers the
// argument) in the consumer's module. Reserved names get an "Arg"
// suffix; no reserved name ends in "Arg", so one suffix always escapes
// every set. Keep this in sync with the locals writeFunc emits:
// ctx/arg/q (signature + receiver), opts (the Explain<Query> method's
// trailing parameter, design 22), the fixed locals below, the indexed
// ord/oseq/nul families (reservedLocal), the imports (importPkgIdents),
// and the frags/shapes vars writeFragsVar/writeShapesVar declare.
func argIdent(param, queryName string) string {
	name := lowerCamel(GoName(param))
	switch name {
	case "ctx", "arg", "q", "opts", "err", "key", "zero", "args", "binds",
		"sqlText", "argIdx", "items", "rows", "i", "row",
		"execStart", "res", "n", "rerr", "tag", "cancel":
		return name + "Arg"
	}
	if reservedLocal.MatchString(name) || shadowsPackageScope(name, queryName) {
		return name + "Arg"
	}
	return name
}

// shadowsPackageScope reports whether a function parameter spelled name
// would hide something the generated function of queryName refers to:
// a Go keyword or predeclared identifier (len, nil, int64, …), an
// imported package, the query's composition table, or — when the query
// name is unexported, so that its types and constructors are spelled
// like parameters — any of the query's own package-level names, which
// all start with the query name.
func shadowsPackageScope(name, queryName string) bool {
	if token.IsKeyword(name) || types.Universe.Lookup(name) != nil || importPkgIdents[name] {
		return true
	}
	lc := lowerCamel(queryName)
	if name == lc+"Frags" || name == lc+"Shapes" {
		return true
	}
	return queryName != "" && lc == queryName && strings.HasPrefix(name, queryName)
}

// tableVar is the package-level variable holding the query's
// composition table: <query>Shapes under strict static expansion,
// <query>Frags otherwise. Exactly one of the two is emitted.
func (g *queryGen) tableVar() string {
	if g.in.ExpandedShapes != nil {
		return lowerCamel(g.in.Q.Name) + "Shapes"
	}
	return lowerCamel(g.in.Q.Name) + "Frags"
}

// filterOnlyParam reports a parameter bound exclusively inside
// @predicate bodies — a constructor argument, not a struct field.
func filterOnlyParam(p *template.Param) bool {
	if len(p.Occurrences) == 0 {
		return false
	}
	for _, occ := range p.Occurrences {
		if !occ.InFilterTree {
			return false
		}
	}
	return true
}

// filterTypeName is the Go type of a query's @filter-tree value:
// <Query><Param>, like the spec's gen.ListOrdersScope.
func filterTypeName(queryName string, filter *template.FilterTree) string {
	return queryName + GoName(filter.Param)
}

// writeFilterConstructors emits the query's own tree type, the typed
// predicate constructors and the explicit Unscoped opt-out. The type is
// what keeps one query's predicates out of another query's tree: a leaf
// is a predicate INDEX, so a leaf built for another query would compose
// as whatever predicate has that index here.
func (g *queryGen) writeFilterConstructors(w *strings.Builder, filter *template.FilterTree, diags *[]diagnostics.Diagnostic) {
	q := g.in.Q
	typ := filterTypeName(q.Name, filter)
	fmt.Fprintf(w, "// %s is a filter tree over the predicates of @filter-tree(%s) in %s.\n", typ, filter.Param, q.Name)
	fmt.Fprintf(w, "// Build one with the %s… constructors and combine them with And / Or;\n", q.Name)
	fmt.Fprint(w, "// a tree of another query is a different type, does not compile here,\n")
	fmt.Fprint(w, "// and cannot be converted to this one.\n")
	// The zero-length array of pointers to the type itself gives every
	// query's type its own underlying type, so Go's struct conversion
	// (identical underlying types) does not apply between two of them.
	// It leads the struct: a trailing zero-size field would be padded.
	fmt.Fprintf(w, "type %s struct {\n\t_    [0]*%s\n\ttree runtime.Tree\n}\n\n", typ, typ)
	fmt.Fprint(w, "// IsZero reports whether t is the zero value: no tree was supplied.\n")
	fmt.Fprintf(w, "func (t %s) IsZero() bool { return t.tree.IsZero() }\n\n", typ)
	fmt.Fprintf(w, "func (t %s) filterTree() runtime.Tree { return t.tree }\n\n", typ)
	fmt.Fprintf(w, "func (%s) ofFilterTree(t runtime.Tree) %s { return %s{tree: t} }\n\n", typ, typ, typ)
	for i, pr := range filter.Predicates {
		var params, args []string
		ok := true
		argOf := map[string]string{} // argument identifier -> parameter
		for _, name := range pr.Params {
			// The constructor's body names the tree type and the runtime
			// package; an argument spelled like either (or like a Go
			// keyword) is suffixed, as argIdent does for a method's.
			arg := lowerCamel(GoName(name))
			if shadowsPackageScope(arg, q.Name) {
				arg += "Arg"
			}
			if prev, dup := argOf[arg]; dup {
				*diags = append(*diags, diagnostics.Errorf(diagnostics.CodeNameCollision, pr.Span,
					"predicate %q: parameters %q and %q both become the constructor argument %s; rename one", pr.Name, prev, name, arg))
				ok = false
				continue
			}
			argOf[arg] = name
			tr, seen := g.in.ParamTypes[name]
			if !seen {
				*diags = append(*diags, diagnostics.Errorf(diagnostics.CodeUnsupportedType, pr.Span,
					"predicate parameter %q has no resolved type", name))
				ok = false
				continue
			}
			goType, tok, eds := g.resolveType(tr)
			*diags = append(*diags, eds...)
			if len(eds) > 0 {
				ok = false
				continue
			}
			if !tok {
				*diags = append(*diags, diagnostics.Errorf(diagnostics.CodeUnsupportedType, pr.Span,
					"no Go mapping for type %s (oid %d) of predicate parameter %q", tr.Name, tr.OID, name))
				ok = false
				continue
			}
			g.addImport(goType.Import)
			params = append(params, arg+" "+goType.Name)
			args = append(args, arg)
		}
		if !ok {
			continue
		}
		fmt.Fprintf(w, "// %s%s builds the %q predicate of @filter-tree(%s).\n",
			q.Name, GoName(pr.Name), pr.Name, commentText(filter.Param))
		fmt.Fprintf(w, "func %s%s(%s) %s {\n\treturn %s{tree: runtime.NewLeaf(%d",
			q.Name, GoName(pr.Name), strings.Join(params, ", "), typ, typ, i)
		for _, a := range args {
			fmt.Fprintf(w, ", %s", a)
		}
		fmt.Fprint(w, ")}\n}\n\n")
	}
	fmt.Fprintf(w, "// %sUnscoped is the explicit, greppable opt-out: it renders TRUE.\n", q.Name)
	fmt.Fprintf(w, "func %sUnscoped() %s { return %s{tree: runtime.Unscoped()} }\n\n", q.Name, typ, typ)
}

// writeShapesVar emits the precomposed shape table (sorted keys for
// deterministic output).
func (g *queryGen) writeShapesVar(w *strings.Builder) {
	fmt.Fprintf(w, "var %sShapes = map[string]runtime.Expanded{\n", lowerCamel(g.in.Q.Name))
	keys := make([]string, 0, len(g.in.ExpandedShapes))
	for k := range g.in.ExpandedShapes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		e := g.in.ExpandedShapes[k]
		fmt.Fprintf(w, "\t%q: {SQL: %q, ArgIdx: []int16{", k, e.SQL)
		for i, a := range e.ArgIdx {
			if i > 0 {
				fmt.Fprint(w, ", ")
			}
			fmt.Fprintf(w, "%d", a)
		}
		fmt.Fprint(w, "}},\n")
	}
	fmt.Fprint(w, "}\n\n")
}

// nullableParam reports a design-20 nullable value parameter. An @in
// list is a slice, never a single nullable value, so it is excluded even
// if a caller passes it in NullableParams.
func (g *queryGen) nullableParam(name string) bool {
	if !g.in.NullableParams[name] {
		return false
	}
	for _, it := range g.in.Q.Items {
		if in, ok := it.(*template.InExpr); ok && in.Param == name {
			return false
		}
	}
	return true
}

func (g *queryGen) addImport(imp string) {
	if imp != "" {
		g.imports[imp] = true
	}
}

func (g *queryGen) writeImports(w *strings.Builder) {
	var std, ext []string
	for imp := range g.imports {
		if strings.Contains(imp, ".") {
			ext = append(ext, imp)
		} else {
			std = append(std, imp)
		}
	}
	sort.Strings(std)
	sort.Strings(ext)
	fmt.Fprint(w, "import (\n")
	for _, imp := range std {
		fmt.Fprintf(w, "\t%q\n", imp)
	}
	if len(ext) > 0 {
		fmt.Fprint(w, "\n")
		for _, imp := range ext {
			fmt.Fprintf(w, "\t%q\n", imp)
		}
	}
	fmt.Fprint(w, ")\n\n")
}

func (g *queryGen) writeFragsVar(w *strings.Builder) {
	fmt.Fprintf(w, "var %sFrags = []runtime.Frag{\n", lowerCamel(g.in.Q.Name))
	for _, f := range g.in.Frags {
		switch f.Kind {
		case runtime.Skel:
			fmt.Fprintf(w, "\t{Kind: runtime.Skel, Text: %q%s},\n", f.Text, spanLits(f.ParamSpans, f.ParamIdx))
		case runtime.Guarded:
			sep := "runtime.SepNone"
			switch f.Sep {
			case runtime.SepAnd:
				sep = "runtime.SepAnd"
			case runtime.SepComma:
				sep = "runtime.SepComma"
			}
			fmt.Fprintf(w, "\t{Kind: runtime.Guarded, GuardMask: %#x, Sep: %s, Text: %q%s},\n",
				f.GuardMask, sep, f.Text, spanLits(f.ParamSpans, f.ParamIdx))
		case runtime.Choose:
			fmt.Fprint(w, "\t{Kind: runtime.Choose, Cases: []runtime.Case{\n")
			for _, c := range f.Cases {
				fmt.Fprintf(w, "\t\t{Text: %q%s},\n", c.Text, spanLits(c.ParamSpans, c.ParamIdx))
			}
			fmt.Fprint(w, "\t}},\n")
		case runtime.InAny:
			fmt.Fprintf(w, "\t{Kind: runtime.InAny, ParamIdx: []int16{%d}},\n", f.ParamIdx[0])
		case runtime.InList:
			fmt.Fprintf(w, "\t{Kind: runtime.InList, Text: %q, ParamIdx: []int16{%d}},\n", f.Text, f.ParamIdx[0])
		case runtime.FilterTree:
			fmt.Fprint(w, "\t{Kind: runtime.FilterTree, Cases: []runtime.Case{\n")
			for _, c := range f.Cases {
				fmt.Fprintf(w, "\t\t{Text: %q%s},\n", c.Text, spanLits(c.ParamSpans, c.ParamIdx))
			}
			fmt.Fprint(w, "\t}},\n")
		case runtime.OrderBy:
			fmt.Fprint(w, "\t{Kind: runtime.OrderBy, Cases: []runtime.Case{\n")
			for _, c := range f.Cases {
				fmt.Fprintf(w, "\t\t{Text: %q%s},\n", c.Text, spanLits(c.ParamSpans, c.ParamIdx))
			}
			fmt.Fprint(w, "\t}")
			if f.Default != nil {
				fmt.Fprintf(w, ", Default: &runtime.Case{Text: %q%s}",
					f.Default.Text, spanLits(f.Default.ParamSpans, f.Default.ParamIdx))
			}
			fmt.Fprint(w, "},\n")
		}
	}
	fmt.Fprint(w, "}\n\n")
}

func spanLits(spans []runtime.Span, idx []int16) string {
	if len(spans) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(", ParamSpans: []runtime.Span{")
	for i, s := range spans {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "{Start: %d, End: %d}", s.Start, s.End)
	}
	b.WriteString("}, ParamIdx: []int16{")
	for i, p := range idx {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%d", p)
	}
	b.WriteString("}")
	return b.String()
}

func (g *queryGen) writeFunc(w *strings.Builder, paramsName, rowName string,
	chooses []chooseMeta, orders []orderMeta, filter *template.FilterTree,
	ins []*template.InExpr, rowFields []field, requiredArgs []requiredArg) string {

	q := g.in.Q

	var ret, zero string
	switch q.Annotation {
	case template.AnnotationMany:
		ret, zero = "([]"+rowName+", error)", "nil"
	case template.AnnotationOne:
		ret, zero = "("+rowName+", error)", "zero"
	case template.AnnotationMaybeOne:
		ret, zero = "(optional.Option["+rowName+"], error)", "zero"
	case template.AnnotationExecRows:
		ret, zero = "(int64, error)", "0"
	default:
		ret, zero = "error", ""
	}
	// Required values come before the params struct, in template order
	// with the tree last, so the signature reads "what you must decide,
	// then what you may vary".
	params := methodParams(requiredArgs, paramsName)
	sig := fmt.Sprintf("%s(%s) %s", q.Name, strings.Join(params, ", "), ret)
	for _, ra := range requiredArgs {
		fmt.Fprintf(w, "// %s is required (%s).\n", ra.name, commentText(ra.doc))
	}
	fmt.Fprintf(w, "func (q *Queries) %s {\n", sig)
	switch q.Annotation {
	case template.AnnotationOne:
		fmt.Fprintf(w, "\tvar zero %s\n", rowName)
	case template.AnnotationMaybeOne:
		// Option's zero value is None, which doubles as the no-row result.
		fmt.Fprintf(w, "\tvar zero optional.Option[%s]\n", rowName)
	}

	errRet := func(errExpr string) string {
		switch q.Annotation {
		case template.AnnotationExec:
			return "return " + errExpr
		default:
			return "return " + zero + ", " + errExpr
		}
	}

	fail := func(rejected, returned string) string {
		return fmt.Sprintf("\t\tq.observeReject(ctx, %q, %s)\n\t\t%s\n", q.Name, rejected, errRet(returned))
	}
	g.writePreamble(w, chooses, orders, filter, ins, requiredArgs, fail)
	argExpr := requiredArgExprs(requiredArgs)

	// The key is passed unencoded: hook only spells it out when a hook
	// is actually installed, so the common no-observability case does
	// not pay for the canonical encoding on every call. A filter tree
	// goes through hookTree, which folds in the `;t=` segment there for
	// the same reason.
	filterField := ""
	if filter != nil {
		filterField = "arg." + GoName(filter.Param)
		if e := argExpr[filter.Param]; e != "" {
			filterField = e
		}
		fmt.Fprintf(w, "\tq.hookTree(key, %s.tree, sqlText)\n", filterField)
	} else {
		fmt.Fprint(w, "\tq.hook(key, sqlText)\n")
	}
	g.writeTimeout(w)
	// The exec clock starts only for observed calls: time.Now is pure
	// waste ahead of an unobserved query. (The time import is declared
	// in emit, ahead of the header.)
	fmt.Fprint(w, "\tvar execStart time.Time\n\tif q.obs.Load() != nil {\n\t\texecStart = time.Now()\n\t}\n")

	// Nullable columns scan through a *T temporary and convert with
	// optional.FromNillable afterwards: the driver keeps seeing exactly
	// the pointer destinations it saw before Option adoption, so no
	// scan path depends on Option implementing sql.Scanner (pgx would
	// route that through a lossy driver.Value detour).
	declTemps := func(indent string) string {
		var b strings.Builder
		n := 0
		for _, f := range rowFields {
			if f.optElem != "" {
				fmt.Fprintf(&b, "%svar nul%d *%s\n", indent, n, f.optElem)
				n++
			}
		}
		return b.String()
	}
	assignTemps := func(indent string) string {
		var b strings.Builder
		n := 0
		for _, f := range rowFields {
			if f.optElem != "" {
				fmt.Fprintf(&b, "%si.%s = optional.FromNillable(nul%d)\n", indent, f.name, n)
				n++
			}
		}
		return b.String()
	}
	scanList := func() string {
		var refs []string
		n := 0
		for _, f := range rowFields {
			if f.optElem != "" {
				refs = append(refs, fmt.Sprintf("&nul%d", n))
				n++
				continue
			}
			refs = append(refs, "&i."+f.name)
		}
		return strings.Join(refs, ", ")
	}

	query, queryRow := "Query", "QueryRow"
	if g.style == runtime.StyleQuestion {
		query, queryRow = "QueryContext", "QueryRowContext"
	}
	// A @filter-tree query's exec event routes through observeExecTree,
	// which folds the `;t=` key segment in under the observer guard —
	// the call site itself must not re-derive it (same discipline as
	// hookTree, and the test that pins it).
	observe := func(indent, rows, errExpr string) string {
		if filter != nil {
			return fmt.Sprintf("%sq.observeExecTree(ctx, %q, key, %s.tree, execStart, %s, %s)\n",
				indent, q.Name, filterField, rows, errExpr)
		}
		return fmt.Sprintf("%sq.observeExec(ctx, %q, key, execStart, %s, %s)\n", indent, q.Name, rows, errExpr)
	}
	switch q.Annotation {
	case template.AnnotationMany:
		fmt.Fprintf(w, "\trows, err := q.db.%s(ctx, sqlText, args...)\n", query)
		fmt.Fprintf(w, "\tif err != nil {\n%s\t\t%s\n\t}\n", observe("\t\t", "-1", "err"), errRet("err"))
		fmt.Fprint(w, "\tdefer rows.Close()\n")
		fmt.Fprintf(w, "\tvar items []%s\n", rowName)
		fmt.Fprint(w, "\tfor rows.Next() {\n")
		fmt.Fprintf(w, "\t\tvar i %s\n", rowName)
		fmt.Fprint(w, declTemps("\t\t"))
		fmt.Fprintf(w, "\t\tif err := rows.Scan(%s); err != nil {\n%s\t\t\treturn nil, err\n\t\t}\n",
			scanList(), observe("\t\t\t", "-1", "err"))
		fmt.Fprint(w, assignTemps("\t\t"))
		fmt.Fprint(w, "\t\titems = append(items, i)\n\t}\n")
		fmt.Fprint(w, observe("\t", "int64(len(items))", "rows.Err()"))
		fmt.Fprint(w, "\treturn items, rows.Err()\n")
	case template.AnnotationOne:
		fmt.Fprintf(w, "\trow := q.db.%s(ctx, sqlText, args...)\n", queryRow)
		fmt.Fprint(w, "\tvar i "+rowName+"\n")
		fmt.Fprint(w, declTemps("\t"))
		fmt.Fprintf(w, "\tif err := row.Scan(%s); err != nil {\n%s\t\treturn zero, err\n\t}\n",
			scanList(), observe("\t\t", "-1", "err"))
		fmt.Fprint(w, assignTemps("\t"))
		fmt.Fprint(w, observe("\t", "1", "nil"))
		fmt.Fprint(w, "\treturn i, nil\n")
	case template.AnnotationMaybeOne:
		noRows := "pgx.ErrNoRows"
		if g.style == runtime.StyleQuestion {
			noRows = "sql.ErrNoRows"
		}
		fmt.Fprintf(w, "\trow := q.db.%s(ctx, sqlText, args...)\n", queryRow)
		fmt.Fprint(w, "\tvar i "+rowName+"\n")
		fmt.Fprint(w, declTemps("\t"))
		fmt.Fprintf(w, "\tif err := row.Scan(%s); err != nil {\n", scanList())
		// The no-row branch is a successful zero-row execution, not an
		// error: the exec event reports rows 0 with a nil error.
		fmt.Fprintf(w, "\t\tif errors.Is(err, %s) {\n%s\t\t\treturn zero, nil\n\t\t}\n",
			noRows, observe("\t\t\t", "0", "nil"))
		fmt.Fprintf(w, "%s\t\treturn zero, err\n\t}\n", observe("\t\t", "-1", "err"))
		fmt.Fprint(w, assignTemps("\t"))
		fmt.Fprint(w, observe("\t", "1", "nil"))
		fmt.Fprint(w, "\treturn optional.Some(i), nil\n")
	case template.AnnotationExecRows:
		if g.style == runtime.StyleQuestion {
			fmt.Fprint(w, "\tres, err := q.db.ExecContext(ctx, sqlText, args...)\n")
			fmt.Fprintf(w, "\tif err != nil {\n%s\t\treturn 0, err\n\t}\n", observe("\t\t", "-1", "err"))
			fmt.Fprintf(w, "\tn, rerr := res.RowsAffected()\n\tif rerr != nil {\n%s\t\treturn 0, rerr\n\t}\n",
				observe("\t\t", "-1", "rerr"))
			fmt.Fprint(w, observe("\t", "n", "nil"))
			fmt.Fprint(w, "\treturn n, nil\n")
		} else {
			fmt.Fprint(w, "\ttag, err := q.db.Exec(ctx, sqlText, args...)\n")
			fmt.Fprintf(w, "\tif err != nil {\n%s\t\treturn 0, err\n\t}\n", observe("\t\t", "-1", "err"))
			fmt.Fprint(w, "\tn := tag.RowsAffected()\n")
			fmt.Fprint(w, observe("\t", "n", "nil"))
			fmt.Fprint(w, "\treturn n, nil\n")
		}
	default: // exec
		if g.style == runtime.StyleQuestion {
			// res.RowsAffected can round-trip on exotic drivers, so the
			// helper consults it only when an observer is installed.
			fmt.Fprint(w, "\tres, err := q.db.ExecContext(ctx, sqlText, args...)\n")
			fmt.Fprintf(w, "\tif err != nil {\n%s\t\treturn err\n\t}\n", observe("\t\t", "-1", "err"))
			fmt.Fprintf(w, "\tq.observeExecResult(ctx, %q, key, execStart, res)\n", q.Name)
		} else {
			fmt.Fprint(w, "\ttag, err := q.db.Exec(ctx, sqlText, args...)\n")
			fmt.Fprintf(w, "\tif err != nil {\n%s\t\treturn err\n\t}\n", observe("\t\t", "-1", "err"))
			fmt.Fprint(w, observe("\t", "tag.RowsAffected()", "nil"))
		}
		fmt.Fprint(w, "\treturn nil\n")
	}
	fmt.Fprint(w, "}\n")
	return sig
}

// writeTimeout emits the method's deadline (design 23), if any. It
// sits after composition — reject branches are not deadline-bound and
// observe the caller's ctx — and before the exec clock and the database
// call; the deferred cancel keeps the deadline over row iteration and
// scanning. A caller's shorter deadline still wins, by context
// semantics. Nothing is emitted when there is no deadline, so such
// methods stay byte-identical to pre-design-23 output. The
// Explain<Query> sibling (design 22) emits the same deadline right
// before its hand-off to the explain helper.
func (g *queryGen) writeTimeout(w *strings.Builder) {
	d, source := g.defTimeout, fmt.Sprintf("query_timeout.default (%s)", g.defTimeout)
	if td := g.in.Q.Timeout; td != nil {
		if td.None {
			return
		}
		d, source = td.Duration, fmt.Sprintf("`-- @timeout %s`", td.Duration)
	}
	if d <= 0 {
		return
	}
	fmt.Fprintf(w, "\t// Deadline from %s (design 23).\n", source)
	fmt.Fprintf(w, "\tctx, cancel := context.WithTimeout(ctx, %s)\n\tdefer cancel()\n", durationLiteral(d))
}

// durationLiteral spells d as `N*time.Unit` with the largest unit
// that divides it exactly — readable, and a pure function of the value
// (determinism). time.Duration's String form is not Go source.
func durationLiteral(d time.Duration) string {
	for _, u := range []struct {
		d    time.Duration
		name string
	}{
		{time.Hour, "Hour"}, {time.Minute, "Minute"}, {time.Second, "Second"},
		{time.Millisecond, "Millisecond"}, {time.Microsecond, "Microsecond"},
	} {
		if d%u.d == 0 {
			return fmt.Sprintf("%d*time.%s", d/u.d, u.name)
		}
	}
	return fmt.Sprintf("%d*time.Nanosecond", d)
}

// methodParams is the parameter list a query method and its explain
// sibling share. Required values come before the params struct, in
// template order with the tree last, so the signature reads "what you
// must decide, then what you may vary".
func methodParams(requiredArgs []requiredArg, paramsName string) []string {
	params := []string{"ctx context.Context"}
	for _, ra := range requiredArgs {
		params = append(params, fmt.Sprintf("%s %s", ra.name, ra.typ))
	}
	return append(params, "arg "+paramsName)
}

// writeExplainFunc emits Explain<Query> (design 22): the query method's
// preamble verbatim — so the EXPLAINed statement and its binds are the
// ones the query method would send — then a hand-off to the db.gen.go
// explain helper instead of execution. It reports to neither the
// OnQuery hook nor the observer: it is not an execution of the query.
func (g *queryGen) writeExplainFunc(w *strings.Builder, paramsName string, chooses []chooseMeta,
	orders []orderMeta, filter *template.FilterTree, ins []*template.InExpr, requiredArgs []requiredArg) {

	q := g.in.Q
	params := append(methodParams(requiredArgs, paramsName), "opts runtime.ExplainOptions")
	fmt.Fprintf(w, "\n// Explain%s EXPLAINs the statement %s would send for these\n", q.Name, q.Name)
	fmt.Fprint(w, "// arguments instead of executing it (design doc 22); with\n")
	fmt.Fprint(w, "// opts.Analyze it runs inside a transaction that is rolled back. On a\n")
	fmt.Fprint(w, "// Queries bound by WithTx that is a savepoint of your transaction: use\n")
	fmt.Fprint(w, "// the transaction for nothing else until the call returns.\n")
	fmt.Fprintf(w, "func (q *Queries) Explain%s(%s) (runtime.Plan, error) {\n", q.Name, strings.Join(params, ", "))
	g.writePreamble(w, chooses, orders, filter, ins, requiredArgs, func(_, returned string) string {
		return fmt.Sprintf("\t\treturn runtime.Plan{}, %s\n", returned)
	})
	if filter != nil {
		treeField := "arg." + GoName(filter.Param)
		if e := requiredArgExprs(requiredArgs)[filter.Param]; e != "" {
			treeField = e
		}
		fmt.Fprintf(w, "\tkey.Trees = []string{%s.tree.Encode()}\n", treeField)
	}
	// The query method's deadline (design 23) bounds its EXPLAIN too:
	// with opts.Analyze the statement really runs, and even a plain
	// EXPLAIN is a round trip the caller budgeted for under this query.
	g.writeTimeout(w)
	fmt.Fprintf(w, "\treturn q.explain(ctx, %q, key.String(), opts, sqlText, args)\n}\n", q.Name)
}

// writePreamble emits everything a generated method does before talking
// to the database: shape-key derivation (with the @choose / @order-by /
// @filter-tree! rejections), composition through q.cache, and bind
// resolution into `sqlText` and `args`. The query method and its
// Explain<Query> sibling (design 22) both call it, which is what makes
// Plan.SQL byte-identical to the executed statement. fail renders the
// body of a rejection branch: the rejected error to report and the error
// expression to return.
func (g *queryGen) writePreamble(w *strings.Builder, chooses []chooseMeta, orders []orderMeta,
	filter *template.FilterTree, ins []*template.InExpr, requiredArgs []requiredArg,
	fail func(rejected, returned string) string) {

	q := g.in.Q
	fragsVar := lowerCamel(q.Name) + "Frags"
	fmt.Fprint(w, "\tvar key runtime.ShapeKey\n")
	for i, atom := range q.GuardAtoms {
		if atom.IsValue() {
			op := "=="
			if atom.Op == "!=" {
				op = "!="
			}
			fmt.Fprintf(w, "\tif arg.%s %s %s {\n\t\tkey.Guards |= 1 << %d\n\t}\n",
				GoName(atom.Param), op, goLiteral(atom), i)
			continue
		}
		fmt.Fprintf(w, "\tif arg.%s.IsPresent() {\n\t\tkey.Guards |= 1 << %d\n\t}\n", GoName(atom.Param), i)
	}
	if len(chooses) > 0 {
		g.imports["fmt"] = true
		var ords []string
		for i, cm := range chooses {
			ord := fmt.Sprintf("ord%d", i)
			ords = append(ords, ord)
			fmt.Fprintf(w, "\t%s, err := runtime.ChooseOrdinal(int(arg.%s), %d, %v)\n",
				ord, GoName(cm.c.Param), cm.numNamed, cm.c.Default != nil)
			fmt.Fprintf(w, "\tif err != nil {\n%s\t}\n", fail("err", fmt.Sprintf("fmt.Errorf(%q, err)", q.Name+": %w")))
		}
		fmt.Fprintf(w, "\tkey.Choices = []uint8{%s}\n", strings.Join(ords, ", "))
	}
	if len(orders) > 0 {
		g.imports["fmt"] = true
		var seqs []string
		for i, om := range orders {
			seq := fmt.Sprintf("oseq%d", i)
			seqs = append(seqs, seq)
			fmt.Fprintf(w, "\t%s, err := runtime.OrderSeq(arg.%s, %d)\n",
				seq, GoName(om.o.Param), len(om.o.Keys))
			fmt.Fprintf(w, "\tif err != nil {\n%s\t}\n", fail("err", fmt.Sprintf("fmt.Errorf(%q, err)", q.Name+": %w")))
		}
		fmt.Fprintf(w, "\tkey.Orders = [][]uint8{%s}\n", strings.Join(seqs, ", "))
	}
	if g.style == runtime.StyleQuestion && len(ins) > 0 {
		var arities []string
		for _, in := range ins {
			arities = append(arities, fmt.Sprintf("int32(len(arg.%s))", GoName(in.Param)))
		}
		fmt.Fprintf(w, "\tkey.Arities = []int32{%s}\n", strings.Join(arities, ", "))
	}

	argExpr := requiredArgExprs(requiredArgs)
	var vals []string
	for _, name := range q.ParamOrder {
		switch {
		case filter != nil && name == filter.Param:
			vals = append(vals, "nil /* tree control */")
		case filterOnlyParam(q.Params[name]):
			vals = append(vals, "nil /* predicate arg */")
		case argExpr[name] != "":
			vals = append(vals, argExpr[name])
		case q.Params[name].Optional && g.nullableParam(name):
			// Omittable[Option[T]]: the composed plan selects this slot
			// only in shapes whose guard is on; inside, None binds NULL.
			vals = append(vals, "arg."+GoName(name)+".OrZero().UnwrapAsPtr()")
		case q.Params[name].Optional:
			// The composed plan selects this slot only in shapes whose
			// guard is on, and Ptr keeps the value the driver sees the
			// same *T every guarded bind has always been (design 17 §2).
			vals = append(vals, "arg."+GoName(name)+".Ptr()")
		case g.nullableParam(name):
			// A nil *T binds SQL NULL (design 20).
			vals = append(vals, "arg."+GoName(name)+".UnwrapAsPtr()")
		default:
			vals = append(vals, "arg."+GoName(name))
		}
	}
	styleArg := ""
	if g.style == runtime.StyleQuestion {
		styleArg = "runtime.StyleQuestion, "
	}
	switch {
	case filter != nil:
		treeField := "arg." + GoName(filter.Param)
		if e := argExpr[filter.Param]; e != "" {
			treeField = e
		}
		if filter.Required {
			// The argument's type keeps `nil` from compiling; this
			// refuses the one zero that still can, the type's zero value.
			fmt.Fprintf(w, "\tif %s.IsZero() {\n%s\t}\n",
				treeField, fail("runtime.ErrFilterRequired", "runtime.ErrFilterRequired"))
		}
		// The tree's `;t=` key segment is NOT derived here: the cache
		// derives it authoritatively, and deriving it a second time for
		// the hook encoded every tree twice per call. hookTree spells it
		// out only when a hook is installed.
		method := "GetTree"
		if g.style == runtime.StyleQuestion {
			method = "GetTreeStyle"
		}
		fmt.Fprintf(w, "\tsqlText, binds, err := q.cache.%s(%s%q, %s, key, %s.tree, runtime.TreeCaps{MaxNodes: %d, MaxDepth: %d})\n",
			method, styleArg, q.Name, fragsVar, treeField, g.caps.MaxNodes, g.caps.MaxDepth)
		fmt.Fprintf(w, "\tif err != nil {\n%s\t}\n", fail("err", "err"))
		fmt.Fprintf(w, "\targs := runtime.ResolveArgs(binds, []any{%s}, runtime.TreeArgs(%s.tree))\n",
			strings.Join(vals, ", "), treeField)
	case g.in.ExpandedShapes != nil:
		fmt.Fprintf(w, "\tsqlText, argIdx, err := runtime.Lookup(%sShapes, key)\n", lowerCamel(q.Name))
		fmt.Fprintf(w, "\tif err != nil {\n%s\t}\n", fail("err", "err"))
		fmt.Fprintf(w, "\targs := runtime.BuildArgs(argIdx, []any{%s})\n", strings.Join(vals, ", "))
	case g.style == runtime.StyleQuestion:
		// The binds path covers slice-element expansion (@in).
		fmt.Fprintf(w, "\tsqlText, binds, err := q.cache.GetBindsStyle(runtime.StyleQuestion, %q, %s, key)\n", q.Name, fragsVar)
		fmt.Fprintf(w, "\tif err != nil {\n%s\t}\n", fail("err", "err"))
		fmt.Fprintf(w, "\targs := runtime.ResolveArgs(binds, []any{%s}, nil)\n", strings.Join(vals, ", "))
	default:
		fmt.Fprintf(w, "\tsqlText, argIdx := q.cache.Get(%q, %s, key)\n", q.Name, fragsVar)
		fmt.Fprintf(w, "\targs := runtime.BuildArgs(argIdx, []any{%s})\n", strings.Join(vals, ", "))
	}
}

// requiredArgExprs maps each required argument's template parameter to
// the expression the body names it by: a required value is an argument,
// not a field, so the body must name it directly.
func requiredArgExprs(requiredArgs []requiredArg) map[string]string {
	argExpr := map[string]string{}
	for _, ra := range requiredArgs {
		argExpr[ra.param] = ra.expr
	}
	return argExpr
}

// treeHookFunc is spliced into db.gen.go only when the package has a
// @filter-tree query. See hookTree's own comment for why the tree's key
// segment is derived here rather than at the call site.
const treeHookFunc = `
// hookTree is hook for a @filter-tree query. The tree's key segment is
// derived here rather than at the call site so that a query without an
// installed hook never encodes its tree twice.
func (q *Queries) hookTree(key runtime.ShapeKey, t runtime.Tree, sql string) {
	if fn := q.onQuery.Load(); fn != nil {
		key.Trees = []string{t.Encode()}
		(*fn)(key.String(), sql)
	}
}

// observeExecTree is observeExec for a @filter-tree query: the tree's
// key segment is folded in here, under the observer guard, so an
// unobserved call never encodes its tree a second time (the same
// trade hookTree makes).
func (q *Queries) observeExecTree(ctx context.Context, query string, key runtime.ShapeKey, t runtime.Tree, start time.Time, rows int64, err error) {
	if o := q.obs.Load(); o != nil {
		key.Trees = []string{t.Encode()}
		(*o).ObserveExec(ctx, query, key.String(), time.Since(start), rows, err)
	}
}
`

// explainHelperPostgres is db.gen.go's Explain<Query> back end for pgx
// (design 22). The rollback defer is registered before rows.Close's, so
// the rows are closed first (LIFO). runtime.ExplainRollback runs the
// rollback under the cleanup deadline and reports its failure with
// runtime.ErrExplainRollback, also when the EXPLAIN failed (§6.2). A caller's pgx.Tx gets the
// statements of runtime.ExplainSavepoint instead of Tx.Begin: pgx names
// its savepoint sp_<n> and leaves it set after the rollback, which
// hides a savepoint of that name the caller holds.
const explainHelperPostgres = `
// explain sends the EXPLAIN form of a composed statement (design doc
// 22). Analyze always runs inside a transaction (a savepoint inside a
// caller's pgx.Tx) that is rolled back, whatever the statement; a DBTX
// that can open neither is refused.
func (q *Queries) explain(ctx context.Context, query, shapeKey string, opts runtime.ExplainOptions, sqlText string, args []any) (plan runtime.Plan, err error) {
	stmt, err := runtime.ExplainStatement(runtime.ExplainPostgres, opts, sqlText)
	if err != nil {
		return runtime.Plan{}, fmt.Errorf("%s: %w", query, err)
	}
	db := q.db
	if opts.Analyze {
		var done func(context.Context) error
		if db, done, err = q.explainTx(ctx); err != nil {
			return runtime.Plan{}, err
		}
		if done == nil {
			return runtime.Plan{}, fmt.Errorf("%s: %w", query, runtime.ErrExplainNoTx)
		}
		defer func() {
			if err = runtime.ExplainRollback(ctx, err, done); err != nil {
				plan = runtime.Plan{}
			}
		}()
	}
	rows, err := db.Query(ctx, stmt, args...)
	if err != nil {
		return runtime.Plan{}, err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err = rows.Scan(&line); err != nil {
			return runtime.Plan{}, err
		}
		lines = append(lines, line)
	}
	if err = rows.Err(); err != nil {
		return runtime.Plan{}, err
	}
	return runtime.Plan{Query: query, ShapeKey: shapeKey, SQL: sqlText, Statement: stmt,
		Format: opts.Format, Analyzed: opts.Analyze, Output: strings.Join(lines, "\n")}, nil
}

// explainTx opens the rolled-back scope an ANALYZE runs in: a
// transaction on a connection or pool, a savepoint inside a caller's
// pgx.Tx. done rolls it back; a nil done means the DBTX can open
// neither. The savepoint's name is new on every call, so it never hides
// a savepoint the caller holds, and it is released after the rollback.
func (q *Queries) explainTx(ctx context.Context) (DBTX, func(context.Context) error, error) {
	switch db := q.db.(type) {
	case pgx.Tx:
		sp := runtime.ExplainSavepoint()
		if _, err := db.Exec(ctx, sp.Savepoint); err != nil {
			return nil, nil, err
		}
		return db, func(c context.Context) error {
			if _, err := db.Exec(c, sp.Rollback); err != nil {
				return err
			}
			_, err := db.Exec(c, sp.Release)
			return err
		}, nil
	case interface {
		Begin(context.Context) (pgx.Tx, error)
	}:
		tx, err := db.Begin(ctx)
		if err != nil {
			return nil, nil, err
		}
		return tx, tx.Rollback, nil
	}
	return nil, nil, nil
}
`

// explainHelperMySQL is the database/sql back end for MySQL. A caller's
// *sql.Tx gets a savepoint rather than a nested transaction (which
// database/sql cannot open), so that transaction stays usable. The
// savepoint's statements come from runtime.ExplainSavepoint, which
// names it anew on every call: MySQL replaces a savepoint whose name is
// set again, so a fixed name would take a caller's savepoint away.
const explainHelperMySQL = `
// explain sends the EXPLAIN form of a composed statement (design doc
// 22). Analyze always runs inside a transaction (a savepoint inside a
// caller's *sql.Tx) that is rolled back, whatever the statement; a DBTX
// that can open neither is refused.
func (q *Queries) explain(ctx context.Context, query, shapeKey string, opts runtime.ExplainOptions, sqlText string, args []any) (plan runtime.Plan, err error) {
	stmt, err := runtime.ExplainStatement(runtime.ExplainMySQL, opts, sqlText)
	if err != nil {
		return runtime.Plan{}, fmt.Errorf("%s: %w", query, err)
	}
	db := q.db
	if opts.Analyze {
		var done func(context.Context) error
		if db, done, err = q.explainTx(ctx); err != nil {
			return runtime.Plan{}, fmt.Errorf("%s: %w", query, err)
		}
		defer func() {
			if err = runtime.ExplainRollback(ctx, err, done); err != nil {
				plan = runtime.Plan{}
			}
		}()
	}
	rows, err := db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return runtime.Plan{}, err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err = rows.Scan(&line); err != nil {
			return runtime.Plan{}, err
		}
		lines = append(lines, line)
	}
	if err = rows.Err(); err != nil {
		return runtime.Plan{}, err
	}
	return runtime.Plan{Query: query, ShapeKey: shapeKey, SQL: sqlText, Statement: stmt,
		Format: opts.Format, Analyzed: opts.Analyze, Output: strings.Join(lines, "\n")}, nil
}

// explainTx opens the rolled-back scope an ANALYZE runs in: a
// transaction on a *sql.DB or *sql.Conn, a savepoint inside a caller's
// *sql.Tx. done rolls it back. The savepoint's name is new on every
// call, so it never replaces a savepoint the caller holds.
func (q *Queries) explainTx(ctx context.Context) (DBTX, func(context.Context) error, error) {
	switch db := q.db.(type) {
	case *sql.Tx:
		sp := runtime.ExplainSavepoint()
		if _, err := db.ExecContext(ctx, sp.Savepoint); err != nil {
			return nil, nil, err
		}
		return db, func(c context.Context) error {
			// sql.ErrTxDone is reported like any other error: it does
			// not say whether the caller's transaction was rolled
			// back or committed.
			if _, err := db.ExecContext(c, sp.Rollback); err != nil {
				return err
			}
			_, err := db.ExecContext(c, sp.Release)
			return err
		}, nil
	case interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	}:
		// runtime.ExplainOwnTx begins the transaction under a context
		// that the call's cancellation does not end, so database/sql
		// never rolls it back behind this code, and bounds
		// Tx.Rollback, which takes no context. Only this transaction,
		// which nothing else holds, is ever left to a rollback that
		// is still running.
		tx, done, err := runtime.ExplainOwnTx(ctx, func(c context.Context) (*sql.Tx, error) { return db.BeginTx(c, nil) })
		if err != nil {
			return nil, nil, err
		}
		return tx, done, nil
	}
	return nil, nil, runtime.ErrExplainNoTx
}
`

// checkSQLModeMySQL is db.gen.go's sql_mode check for MySQL packages
// (design 06 §2.1). Nothing generated calls it: a caller opts in.
const checkSQLModeMySQL = `
// CheckSQLMode reads @@SESSION.sql_mode on the connection this call
// runs on and returns an error wrapping runtime.ErrMySQLSQLMode when
// that session has a mode under which the server parses a statement
// differently from the way sqletch verified it
// (runtime.MySQLParseModes). It answers for that one session only: a
// *sql.DB is a pool, so set sql_mode in the DSN, where every pooled
// connection gets it, and call this once at startup, or call it on
// each *sql.Conn you hand to New.
func (q *Queries) CheckSQLMode(ctx context.Context) error {
	return runtime.CheckMySQLSQLMode(q.db.QueryRowContext(ctx, runtime.MySQLSQLModeQuery))
}
`

// explainHelperSQLite is the database/sql back end for SQLite. SQLite
// has no EXPLAIN ANALYZE; runtime.ExplainStatement refuses it before any
// database work, so no transaction machinery is emitted.
const explainHelperSQLite = `
// explain sends EXPLAIN QUERY PLAN for a composed statement (design doc
// 22) and renders its rows with runtime.SQLitePlan.
func (q *Queries) explain(ctx context.Context, query, shapeKey string, opts runtime.ExplainOptions, sqlText string, args []any) (runtime.Plan, error) {
	stmt, err := runtime.ExplainStatement(runtime.ExplainSQLite, opts, sqlText)
	if err != nil {
		return runtime.Plan{}, fmt.Errorf("%s: %w", query, err)
	}
	rows, err := q.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return runtime.Plan{}, err
	}
	defer rows.Close()
	var steps []runtime.SQLitePlanRow
	for rows.Next() {
		var r runtime.SQLitePlanRow
		var notused int64
		if err := rows.Scan(&r.ID, &r.Parent, &notused, &r.Detail); err != nil {
			return runtime.Plan{}, err
		}
		steps = append(steps, r)
	}
	if err := rows.Err(); err != nil {
		return runtime.Plan{}, err
	}
	out, err := runtime.SQLitePlan(steps, opts.Format)
	if err != nil {
		return runtime.Plan{}, err
	}
	return runtime.Plan{Query: query, ShapeKey: shapeKey, SQL: sqlText, Statement: stmt,
		Format: opts.Format, Output: out}, nil
}
`

// shapeSpaceEntry renders one query's ShapeSpace registry line. The
// enumerable count is internal/shape.Count — guard sets × @choose
// ordinals × @order-by selections, the PostgreSQL view in which @in
// adds no dimension — saturated to uint64. Unbounded dimensions
// (@filter-tree structure always; @in arity on expanding dialects)
// are flagged, never folded into the number.
func shapeSpaceEntry(q *template.QueryTemplate, style runtime.Style) string {
	cnt := shape.Count(q)
	enumerable := uint64(math.MaxUint64)
	exact := cnt.IsUint64()
	if exact {
		enumerable = cnt.Uint64()
	}
	unbounded := false
	for _, it := range q.Items {
		switch it.(type) {
		case *template.FilterTree:
			unbounded = true
		case *template.InExpr:
			if style == runtime.StyleQuestion {
				unbounded = true
			}
		}
	}
	return fmt.Sprintf("\t%q: {Enumerable: %d, Exact: %v, Unbounded: %v},",
		q.Name, enumerable, exact, unbounded)
}

// shapeSpaceVar assembles the registry (entries arrive in sorted query
// order — the caller iterates the sorted inputs).
func shapeSpaceVar(entries []string) string {
	var b strings.Builder
	b.WriteString(`// ShapeSpace describes each query's reachable shape space, computed
// at generate time (design doc 18): the enumerable dimensions' shape
// count, whether that count is exact (large @order-by permutation
// spaces saturate at MaxUint64), and whether unbounded dimensions
// exist (@filter-tree structure; @in arity on expanding dialects) —
// under which used-vs-reachable coverage is a floor, never a ratio.
var ShapeSpace = map[string]runtime.ShapeSpaceInfo{
`)
	for _, e := range entries {
		b.WriteString(e)
		b.WriteString("\n")
	}
	b.WriteString("}\n")
	return b.String()
}

// orderChainFuncDiags refuses an @order-by block whose keys map to
// one Go name: their Asc/Desc constants and their chain functions
// would be declared twice.
func orderChainFuncDiags(o *template.OrderBy) []diagnostics.Diagnostic {
	var diags []diagnostics.Diagnostic
	seen := map[string]string{} // Go name -> key
	for _, k := range o.Keys {
		name := GoName(k.Name)
		if prev, dup := seen[name]; dup {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeNameCollision, k.Span,
				"@key(%s) and @key(%s) of @order-by(%s) both generate the name %s; rename one",
				prev, k.Name, o.Param, name))
			continue
		}
		seen[name] = k.Name
	}
	return diags
}

// orderChainFunc names the function that selects key in a block's
// typed key chain (design 27).
func orderChainFunc(prefix, key string) string {
	return prefix + "By" + GoName(key)
}

// writeOrderChain emits one @order-by block's typed key chain (design
// 27): a generic type with one type parameter per key, a constructor
// whose every type argument is runtime.OrderKeyFree, and one function per
// key. A key's function accepts only a chain whose parameter for that
// key is OrderKeyFree and returns the chain with it replaced by
// OrderKeyUsed, so the result cannot be passed to the same function
// again — nor converted back, since the type's first field makes each
// state a distinct underlying type.
//
// These are functions, not methods, on purpose: the compiler
// instantiates every method of an instantiated type, and a method
// returning another instantiation would make it instantiate all 2^n
// states of an n-key block. A function is instantiated only where it
// is called.
func writeOrderChain(w *strings.Builder, om orderMeta, prefix string) {
	n := len(om.o.Keys)
	// inst is the chain's type with the key at pos in the given state
	// and every other key left to its type parameter.
	inst := func(pos int, state string) string {
		args := make([]string, n)
		for i := range args {
			args[i] = fmt.Sprintf("K%d", i)
		}
		args[pos] = state
		return om.chainName + "[" + strings.Join(args, ", ") + "]"
	}
	all := make([]string, n)
	free := make([]string, n)
	for i := range all {
		all[i] = fmt.Sprintf("K%d", i)
		free[i] = "runtime.OrderKeyFree"
	}
	fresh := om.chainName + "[" + strings.Join(free, ", ") + "]"
	recv := om.chainName + "[" + strings.Join(all, ", ") + "]"

	fmt.Fprintf(w, "// %s is a %s key selection under construction. Each\n", om.chainName, GoName(om.o.Param))
	fmt.Fprintf(w, "// %sBy<Key> function adds one key, in priority order, and can be\n", prefix)
	fmt.Fprintf(w, "// applied once per selection: adding a key twice does not compile,\n")
	fmt.Fprintf(w, "// whatever the direction. Keys returns the selection for the params\n")
	fmt.Fprintf(w, "// struct. A selection computed at run time is written as a\n")
	fmt.Fprintf(w, "// []%s instead.\n", om.typeName)
	// The zero-size first field mentions every type parameter. Without
	// it all states would share one underlying type, and an explicit
	// conversion — Order[Free, Free](chainHoldingEmail) — would hand a
	// used key back. It comes first: a trailing zero-size field would
	// make the compiler pad the struct.
	state := make([]string, n)
	for i := range state {
		state[i] = "_ " + all[i]
	}
	fmt.Fprintf(w, "type %s[%s runtime.OrderKeyState] struct {\n\t_ [0]struct{ %s }\n\tkeys []%s\n}\n\n",
		om.chainName, strings.Join(all, ", "), strings.Join(state, "; "), om.typeName)

	fmt.Fprintf(w, "// New%s starts an empty selection.\n", om.chainName)
	fmt.Fprintf(w, "func New%s() %s {\n\treturn %s{}\n}\n\n", om.chainName, fresh, fresh)

	fmt.Fprintf(w, "// Keys returns the selected keys, first priority first; nil when none\n")
	fmt.Fprintf(w, "// is selected.\n")
	fmt.Fprintf(w, "func (o %s) Keys() []%s {\n\treturn append([]%s(nil), o.keys...)\n}\n\n",
		recv, om.typeName, om.typeName)

	for i, k := range om.o.Keys {
		others := append(append([]string(nil), all[:i]...), all[i+1:]...)
		typeParams := ""
		if len(others) > 0 {
			typeParams = "[" + strings.Join(others, ", ") + " runtime.OrderKeyState]"
		}
		used := inst(i, "runtime.OrderKeyUsed")
		fmt.Fprintf(w, "// %s adds the %s key to a selection that does not hold it yet.\n",
			orderChainFunc(prefix, k.Name), k.Name)
		fmt.Fprintf(w, "func %s%s(o %s, d runtime.OrderDirection) %s {\n",
			orderChainFunc(prefix, k.Name), typeParams, inst(i, "runtime.OrderKeyFree"), used)
		fmt.Fprintf(w, "\treturn %s{keys: runtime.OrderChainAppend(o.keys, %s%sAsc, d)}\n}\n\n",
			used, prefix, GoName(k.Name))
	}
}

func anyFilterTree(queries []QueryInput) bool {
	for _, in := range queries {
		for _, it := range in.Q.Items {
			if _, ok := it.(*template.FilterTree); ok {
				return true
			}
		}
	}
	return false
}

func dbFile(pkg string, treeHook string, shapeSpace string) string {
	return fmt.Sprintf(`// Code generated by sqletch. DO NOT EDIT.

package %s

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/moznion/go-sqletch/runtime"
)

// DBTX matches sqlc's pgx flavor: a pgx.Conn, pgxpool.Pool, or pgx.Tx
// satisfies it, so sqlc- and sqletch-generated code share transactions.
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type Queries struct {
	db      DBTX
	cache   *runtime.ComposedCache
	onQuery atomic.Pointer[func(shapeKey, sql string)]
	obs     atomic.Pointer[runtime.Observer]
}

func New(db DBTX) *Queries {
	return &Queries{db: db, cache: runtime.NewComposedCache(256)}
}

// WithTx returns a Queries that runs on tx. Where the database has
// EXPLAIN ANALYZE, an Explain method called with opts.Analyze on it
// executes its statement between a savepoint and the rollback to that
// savepoint, and the rollback undoes everything the transaction did in
// between. Wait for such a call to return before you run another query
// or Explain, or Commit or Rollback, on the same transaction.
func (q *Queries) WithTx(tx pgx.Tx) *Queries {
	nq := &Queries{db: tx, cache: q.cache}
	if p := q.onQuery.Load(); p != nil {
		nq.onQuery.Store(p)
	}
	if p := q.obs.Load(); p != nil {
		nq.obs.Store(p)
	}
	return nq
}

// OnQuery installs an observability hook receiving the shape key and
// the composed SQL of every call.
func (q *Queries) OnQuery(fn func(shapeKey, sql string)) {
	if fn == nil {
		q.onQuery.Store(nil)
	} else {
		q.onQuery.Store(&fn)
	}
}

// SetObserver installs a runtime observer receiving compose, exec,
// and reject events for every query on this Queries value and any
// WithTx derivative (design doc 18). Install it before serving
// traffic; Cache() exposes the same cache for scrape-time Stats and
// TopShapes.
func (q *Queries) SetObserver(o runtime.Observer) {
	if o == nil {
		q.obs.Store(nil)
	} else {
		q.obs.Store(&o)
	}
	q.cache.SetObserver(o)
}

// Cache exposes the composed-SQL cache for scrape-time inspection
// (Stats, TopShapes). Mutating it is the generated code's business,
// not the caller's.
func (q *Queries) Cache() *runtime.ComposedCache { return q.cache }

func (q *Queries) hook(key runtime.ShapeKey, sql string) {
	if fn := q.onQuery.Load(); fn != nil {
		(*fn)(key.String(), sql)
	}
}

// observeExec encodes the key only when an observer is installed: an
// unobserved call must not pay for the canonical encoding.
func (q *Queries) observeExec(ctx context.Context, query string, key runtime.ShapeKey, start time.Time, rows int64, err error) {
	if o := q.obs.Load(); o != nil {
		(*o).ObserveExec(ctx, query, key.String(), time.Since(start), rows, err)
	}
}

func (q *Queries) observeReject(ctx context.Context, query string, err error) {
	if o := q.obs.Load(); o != nil {
		(*o).ObserveReject(ctx, query, err)
	}
}
%s
%s
// filterTreeOf is a query's own @filter-tree type.
type filterTreeOf[T any] interface {
	filterTree() runtime.Tree
	ofFilterTree(runtime.Tree) T
}

// And / Or combine @filter-tree predicates built with the generated
// per-query constructors. Every operand is of one query's tree type,
// which is also the result's type: predicates of two queries do not
// combine, and a call without operands does not compile.
func And[T filterTreeOf[T]](ts ...T) T {
	var zero T
	return zero.ofFilterTree(runtime.And(filterTrees(ts)...))
}

// Or is And's disjunctive counterpart.
func Or[T filterTreeOf[T]](ts ...T) T {
	var zero T
	return zero.ofFilterTree(runtime.Or(filterTrees(ts)...))
}

func filterTrees[T filterTreeOf[T]](ts []T) []runtime.Tree {
	out := make([]runtime.Tree, len(ts))
	for i, t := range ts {
		out[i] = t.filterTree()
	}
	return out
}
`, pkg, treeHook, shapeSpace)
}

func dbFileQuestion(pkg string, extraImports []string, treeHook string, shapeSpace string) string {
	imports := []string{"context", "database/sql", "fmt", "sync/atomic", "time"}
	imports = append(imports, extraImports...)
	sort.Strings(imports)
	var imp strings.Builder
	for _, i := range imports {
		fmt.Fprintf(&imp, "\t%q\n", i)
	}
	return fmt.Sprintf(`// Code generated by sqletch. DO NOT EDIT.

package %s

import (
%s
	"github.com/moznion/go-sqletch/runtime"
)

// DBTX matches sqlc's database/sql flavor: a *sql.DB or *sql.Tx
// satisfies it, so sqlc- and sqletch-generated code share transactions.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type Queries struct {
	db      DBTX
	cache   *runtime.ComposedCache
	onQuery atomic.Pointer[func(shapeKey, sql string)]
	obs     atomic.Pointer[runtime.Observer]
}

func New(db DBTX) *Queries {
	return &Queries{db: db, cache: runtime.NewComposedCache(256)}
}

// WithTx returns a Queries that runs on tx. Where the database has
// EXPLAIN ANALYZE, an Explain method called with opts.Analyze on it
// executes its statement between a savepoint and the rollback to that
// savepoint, and the rollback undoes everything the transaction did in
// between. Wait for such a call to return before you run another query
// or Explain, or Commit or Rollback, on the same transaction.
func (q *Queries) WithTx(tx *sql.Tx) *Queries {
	nq := &Queries{db: tx, cache: q.cache}
	if p := q.onQuery.Load(); p != nil {
		nq.onQuery.Store(p)
	}
	if p := q.obs.Load(); p != nil {
		nq.obs.Store(p)
	}
	return nq
}

// OnQuery installs an observability hook receiving the shape key and
// the composed SQL of every call.
func (q *Queries) OnQuery(fn func(shapeKey, sql string)) {
	if fn == nil {
		q.onQuery.Store(nil)
	} else {
		q.onQuery.Store(&fn)
	}
}

// SetObserver installs a runtime observer receiving compose, exec,
// and reject events for every query on this Queries value and any
// WithTx derivative (design doc 18). Install it before serving
// traffic; Cache() exposes the same cache for scrape-time Stats and
// TopShapes.
func (q *Queries) SetObserver(o runtime.Observer) {
	if o == nil {
		q.obs.Store(nil)
	} else {
		q.obs.Store(&o)
	}
	q.cache.SetObserver(o)
}

// Cache exposes the composed-SQL cache for scrape-time inspection
// (Stats, TopShapes). Mutating it is the generated code's business,
// not the caller's.
func (q *Queries) Cache() *runtime.ComposedCache { return q.cache }

func (q *Queries) hook(key runtime.ShapeKey, sql string) {
	if fn := q.onQuery.Load(); fn != nil {
		(*fn)(key.String(), sql)
	}
}

// observeExec encodes the key only when an observer is installed: an
// unobserved call must not pay for the canonical encoding.
func (q *Queries) observeExec(ctx context.Context, query string, key runtime.ShapeKey, start time.Time, rows int64, err error) {
	if o := q.obs.Load(); o != nil {
		(*o).ObserveExec(ctx, query, key.String(), time.Since(start), rows, err)
	}
}

func (q *Queries) observeReject(ctx context.Context, query string, err error) {
	if o := q.obs.Load(); o != nil {
		(*o).ObserveReject(ctx, query, err)
	}
}

// observeExecResult consults RowsAffected only when an observer is
// installed: some drivers make it a round-trip.
func (q *Queries) observeExecResult(ctx context.Context, query string, key runtime.ShapeKey, start time.Time, res sql.Result) {
	o := q.obs.Load()
	if o == nil {
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		n = -1
	}
	(*o).ObserveExec(ctx, query, key.String(), time.Since(start), n, nil)
}
%s
%s
// filterTreeOf is a query's own @filter-tree type.
type filterTreeOf[T any] interface {
	filterTree() runtime.Tree
	ofFilterTree(runtime.Tree) T
}

// And / Or combine @filter-tree predicates built with the generated
// per-query constructors. Every operand is of one query's tree type,
// which is also the result's type: predicates of two queries do not
// combine, and a call without operands does not compile.
func And[T filterTreeOf[T]](ts ...T) T {
	var zero T
	return zero.ofFilterTree(runtime.And(filterTrees(ts)...))
}

// Or is And's disjunctive counterpart.
func Or[T filterTreeOf[T]](ts ...T) T {
	var zero T
	return zero.ofFilterTree(runtime.Or(filterTrees(ts)...))
}

func filterTrees[T filterTreeOf[T]](ts []T) []runtime.Tree {
	out := make([]runtime.Tree, len(ts))
	for i, t := range ts {
		out[i] = t.filterTree()
	}
	return out
}
`, pkg, imp.String(), treeHook, shapeSpace)
}

func querierFile(pkg string, sigs []string, extraImports map[string]bool) string {
	var b strings.Builder
	// Group standard library and external imports with a blank line
	// between them, the same way writeImports does: gofmt leaves an
	// ungrouped block alone but goimports rewrites it, and CI runs both.
	std := []string{"context"}
	var ext []string
	for imp := range extraImports {
		switch {
		case imp == "" || imp == "context":
		case strings.Contains(imp, "."):
			ext = append(ext, imp)
		default:
			std = append(std, imp)
		}
	}
	sort.Strings(std)
	sort.Strings(ext)
	fmt.Fprintf(&b, "// Code generated by sqletch. DO NOT EDIT.\n\npackage %s\n\nimport (\n", pkg)
	for _, imp := range std {
		fmt.Fprintf(&b, "\t%q\n", imp)
	}
	if len(ext) > 0 {
		fmt.Fprint(&b, "\n")
		for _, imp := range ext {
			fmt.Fprintf(&b, "\t%q\n", imp)
		}
	}
	fmt.Fprint(&b, ")\n\n")
	fmt.Fprint(&b, "// Querier lets user code mock the generated queries.\ntype Querier interface {\n")
	for _, s := range sigs {
		fmt.Fprintf(&b, "\t%s\n", s)
	}
	fmt.Fprint(&b, "}\n\nvar _ Querier = (*Queries)(nil)\n")
	return b.String()
}

// valueAtomGoType returns the Go type of a pure @when control
// parameter (typed by its literal).
func valueAtomGoType(q *template.QueryTemplate, name string) (string, bool) {
	for _, g := range q.GuardAtoms {
		if g.Param != name || !g.IsValue() {
			continue
		}
		switch g.Kind {
		case template.ValueString:
			return "string", true
		case template.ValueInt:
			return "int64", true
		case template.ValueBool:
			return "bool", true
		}
	}
	return "", false
}

// goLiteral renders a @when literal as a Go expression.
func goLiteral(g template.GuardAtom) string {
	if g.Kind == template.ValueString {
		return fmt.Sprintf("%q", g.Value)
	}
	// int / bool value atoms are emitted verbatim. The scanner guarantees
	// integers are plain decimal digit runs that fit int64 (whenIntError
	// rejects leading-zero octal ambiguity and overflow), and booleans are
	// lowercased true/false, so each is a valid Go literal meaning exactly
	// what the template wrote.
	return g.Value
}

func paramSpanOf(q *template.QueryTemplate, name string) diagnostics.Span {
	if p := q.Params[name]; p != nil && len(p.Occurrences) > 0 {
		return p.Occurrences[0].Span
	}
	return q.HeaderSpan
}

// pascalToSnake maps a query name to its generated file stem. A run of
// capitals is ONE word — FindUserByUserID -> find_user_by_user_id,
// ParseHTTPRequest -> parse_http_request — so the initialisms GoName
// produces (doc: naming.go) survive the round trip; an underscore
// already present in the name is never doubled.
func pascalToSnake(name string) string {
	rs := []rune(name)
	var b strings.Builder
	for i, r := range rs {
		if i > 0 && unicode.IsUpper(r) && rs[i-1] != '_' {
			// A word starts here when the previous rune is not itself a
			// capital (userID -> user_id), or when this capital is the
			// last of a run and a lowercase follows (HTTPRequest ->
			// http_request).
			if !unicode.IsUpper(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1])) {
				b.WriteRune('_')
			}
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
