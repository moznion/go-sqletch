package codegen

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

// orderChainQuery is a query ListUsers with one @order-by(sort) block
// over the given keys.
func orderChainQuery(keys ...string) string {
	var b strings.Builder
	b.WriteString("-- name: ListUsers :many\nSELECT u.id FROM users AS u\n@order-by(sort)\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "@key(%s)\nu.%s\n", k, k)
	}
	b.WriteString("@end\nLIMIT :limit;\n")
	return b.String()
}

func orderChainInput(t *testing.T, src string) QueryInput {
	t.Helper()
	q := scanOne(t, src)
	return QueryInput{
		Q: q, Frags: BuildFrags(postgres.Profile{}, q),
		Columns:    []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20}}},
		Nullable:   []bool{false},
		ParamTypes: map[string]dialect.TypeRef{"limit": {OID: 20}},
	}
}

func generateOrderChain(t *testing.T, keys ...string) map[string][]byte {
	t.Helper()
	files, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{},
		[]QueryInput{orderChainInput(t, orderChainQuery(keys...))})
	if diagnostics.HasErrors(diags) {
		t.Fatalf("generate: %+v", diags)
	}
	return files
}

// Design 27 §4.1: the declarations one @order-by block adds. A key's
// function takes a chain whose position for that key is OrderKeyFree
// and returns one whose position is OrderKeyUsed — which is the whole
// mechanism — and leaves every other position to a type parameter.
func TestGenerate_OrderChainDeclarations(t *testing.T) {
	files := generateOrderChain(t, "created_at", "email", "id")
	src := string(files["list_users.sql.gen.go"])
	for _, want := range []string{
		`type ListUsersSortOrder\[K0, K1, K2 runtime\.OrderKeyState\] struct \{\n\t_\s+\[0\]struct \{\n\t\t_ K0\n\t\t_ K1\n\t\t_ K2\n\t\}\n\tkeys \[\]ListUsersSortKey\n\}`,
		`func NewListUsersSortOrder\(\) ListUsersSortOrder\[runtime\.OrderKeyFree, runtime\.OrderKeyFree, runtime\.OrderKeyFree\] \{`,
		`func \(o ListUsersSortOrder\[K0, K1, K2\]\) Keys\(\) \[\]ListUsersSortKey \{`,
		`func ListUsersSortByCreatedAt\[K1, K2 runtime\.OrderKeyState\]\(o ListUsersSortOrder\[runtime\.OrderKeyFree, K1, K2\], d runtime\.OrderDirection\) ListUsersSortOrder\[runtime\.OrderKeyUsed, K1, K2\] \{`,
		`runtime\.OrderChainAppend\(o\.keys, ListUsersSortCreatedAtAsc, d\)`,
		`func ListUsersSortByEmail\[K0, K2 runtime\.OrderKeyState\]\(o ListUsersSortOrder\[K0, runtime\.OrderKeyFree, K2\], d runtime\.OrderDirection\) ListUsersSortOrder\[K0, runtime\.OrderKeyUsed, K2\] \{`,
		`runtime\.OrderChainAppend\(o\.keys, ListUsersSortEmailAsc, d\)`,
		`func ListUsersSortByID\[K0, K1 runtime\.OrderKeyState\]\(o ListUsersSortOrder\[K0, K1, runtime\.OrderKeyFree\], d runtime\.OrderDirection\) ListUsersSortOrder\[K0, K1, runtime\.OrderKeyUsed\] \{`,
		`runtime\.OrderChainAppend\(o\.keys, ListUsersSortIDAsc, d\)`,
		// D2: the slice API is untouched.
		`Sort\s+\[\]ListUsersSortKey`,
		`ListUsersSortEmailDesc\s+ListUsersSortKey = 3`,
		`runtime\.OrderSeq\(arg\.Sort, 3\)`,
	} {
		if !regexp.MustCompile(want).MatchString(src) {
			t.Errorf("generated code missing pattern %q\n----\n%s", want, src)
		}
	}
	// The chain is functions, not methods: a method that returns another
	// instantiation makes the compiler instantiate every reachable state
	// (2^n for n keys). Keys is the only method the type may have.
	if m := regexp.MustCompile(`(?m)^func \(o ListUsersSortOrder\[[^\]]*\]\) (\w+)`).FindAllStringSubmatch(src, -1); len(m) != 1 || m[0][1] != "Keys" {
		t.Errorf("the chain type must declare exactly the Keys method, got %v", m)
	}

	again := generateOrderChain(t, "created_at", "email", "id")
	for name := range files {
		if string(files[name]) != string(again[name]) {
			t.Errorf("%s differs across generations", name)
		}
	}
}

// A one-key block has no other key to stay generic over: its function
// takes no type parameters.
func TestGenerate_OrderChainSingleKey(t *testing.T) {
	src := string(generateOrderChain(t, "email")["list_users.sql.gen.go"])
	want := "func ListUsersSortByEmail(o ListUsersSortOrder[runtime.OrderKeyFree], d runtime.OrderDirection) ListUsersSortOrder[runtime.OrderKeyUsed] {"
	if !strings.Contains(src, want) {
		t.Errorf("missing %q\n----\n%s", want, src)
	}
}

// A query without an @order-by block gains nothing: packages that do
// not use the feature must regenerate byte-identically.
func TestGenerate_OrderChainAbsentWithoutBlock(t *testing.T) {
	for name, src := range generateUC1(t) {
		if strings.Contains(string(src), "OrderKey") || strings.Contains(string(src), "OrderChain") {
			t.Errorf("%s mentions the key chain without any @order-by block", name)
		}
	}
}

// Names the chain needs (design 27 §4.5). Each of these would otherwise
// reach the consumer as generated code that does not compile.
func TestGenerate_OrderChainNames(t *testing.T) {
	chooseInput := func(name, param string) QueryInput {
		q := scanOne(t, "-- name: "+name+" :many\nSELECT\n@choose("+param+")\n@case(daily)\n"+
			"date_trunc('day', u.created_at)\n@case(weekly)\ndate_trunc('week', u.created_at)\n@end\n"+
			" AS bucket\nFROM users AS u;\n")
		return QueryInput{
			Q: q, Frags: BuildFrags(postgres.Profile{}, q),
			Columns:    []dialect.ColumnDesc{{Name: "bucket", Type: dialect.TypeRef{OID: 1184}}},
			Nullable:   []bool{false},
			ParamTypes: map[string]dialect.TypeRef{},
		}
	}
	collides := func(t *testing.T, ins ...QueryInput) {
		t.Helper()
		files, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, ins)
		if !hasCode(diags, diagnostics.CodeNameCollision) {
			t.Errorf("want SQLETCH310, got %+v", diags)
		}
		if len(files) != 0 && files["db.gen.go"] != nil {
			t.Errorf("a colliding package must not be emitted, got %v", keysOf(files))
		}
	}

	t.Run("the chain type collides with another query's type", func(t *testing.T) {
		// ListUsers @order-by(sort) -> ListUsersSortOrder;
		// ListUsersSort @choose(order) -> ListUsersSortOrder.
		collides(t, orderChainInput(t, orderChainQuery("email")), chooseInput("ListUsersSort", "order"))
	})
	t.Run("the constructor collides with another query's type", func(t *testing.T) {
		// NewListUsers @choose(sort_order) -> NewListUsersSortOrder.
		collides(t, orderChainInput(t, orderChainQuery("email")), chooseInput("NewListUsers", "sort_order"))
	})
	t.Run("a key function collides with another query's type", func(t *testing.T) {
		// ListUsers @key(email) -> ListUsersSortByEmail;
		// ListUsers... @choose(sort_by_email) of query ListUsers is the
		// same name, so use a second query that derives it.
		collides(t, orderChainInput(t, orderChainQuery("email")), chooseInput("ListUsersSortBy", "email"))
	})
	t.Run("a key function collides with a key constant of its own block", func(t *testing.T) {
		// @key(by_x) -> constant ListUsersSortByXAsc;
		// @key(x_asc) -> function ListUsersSortByXAsc.
		collides(t, orderChainInput(t, orderChainQuery("by_x", "x_asc")))
	})
	t.Run("two keys of one block map to one Go name", func(t *testing.T) {
		// @key(id) and @key(i_d) are distinct to the scanner and both
		// GoName to ID: the constants and the chain function would be
		// declared twice.
		in := orderChainInput(t, orderChainQuery("email", "id", "i_d"))
		_, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, []QueryInput{in})
		var got []diagnostics.Diagnostic
		for _, d := range diags {
			if d.Code == diagnostics.CodeNameCollision {
				got = append(got, d)
			}
		}
		var second diagnostics.Span
		for _, it := range in.Q.Items {
			if o, ok := it.(*template.OrderBy); ok {
				second = o.Keys[2].Span
			}
		}
		if len(got) != 1 || got[0].Span != second {
			t.Fatalf("want one SQLETCH310 at the second key %+v, got %+v", second, diags)
		}
		for _, want := range []string{"@key(id)", "@key(i_d)", "ID"} {
			if !strings.Contains(got[0].Message, want) {
				t.Errorf("message %q does not name %s", got[0].Message, want)
			}
		}
	})
	t.Run("a key named keys is an ordinary key", func(t *testing.T) {
		src := string(generateOrderChain(t, "email", "keys")["list_users.sql.gen.go"])
		if !strings.Contains(src, "func ListUsersSortByKeys[") {
			t.Errorf("missing ListUsersSortByKeys\n----\n%s", src)
		}
	})
}

// orderChainExpr spells a selection as source: the key functions
// nested, first priority innermost. steps are (Go key name, direction)
// pairs.
func orderChainExpr(pkg string, steps ...[2]string) string {
	expr := pkg + ".NewListUsersSortOrder()"
	for _, s := range steps {
		expr = pkg + ".ListUsersSortBy" + s[0] + "(" + expr + ", " + s[1] + ")"
	}
	return expr
}

// The type-level claim, judged by the Go compiler rather than by
// reading the emitted text: every way of selecting a key twice is
// rejected at the second call, and selecting each key once is accepted.
func TestGenerate_OrderChainDuplicateDoesNotCompile(t *testing.T) {
	const head = "package main\n\nimport (\n\t\"sqletchgen/gen\"\n\n\t\"github.com/moznion/go-sqletch/runtime\"\n)\n\nfunc main() {\n"
	asc, desc := "runtime.Asc", "runtime.Desc"
	cases := map[string]string{
		"samedir": "\to := " + orderChainExpr("gen", [2]string{"Email", asc}) + "\n" +
			"\t_ = gen.ListUsersSortByEmail(o, runtime.Asc) // DUP\n",
		"opposite": "\to := " + orderChainExpr("gen", [2]string{"CreatedAt", asc}) + "\n" +
			"\t_ = gen.ListUsersSortByCreatedAt(o, runtime.Desc) // DUP\n",
		"between": "\to := " + orderChainExpr("gen", [2]string{"ID", desc}, [2]string{"Email", asc}) + "\n" +
			"\t_ = gen.ListUsersSortByID(o, runtime.Asc) // DUP\n",
		"lastkey": "\to := " + orderChainExpr("gen", [2]string{"CreatedAt", asc}, [2]string{"Email", asc}, [2]string{"ID", asc}) + "\n" +
			"\t_ = gen.ListUsersSortByID(o, runtime.Desc) // DUP\n",
		"nested": "\t_ = gen.ListUsersSortByEmail(gen.ListUsersSortByEmail(gen.NewListUsersSortOrder(), runtime.Asc), runtime.Desc) // DUP\n",
		// The states must be distinct underlying types, or a conversion
		// would hand a used key back: Order[Free, …](chain holding it).
		"convert": "\to := " + orderChainExpr("gen", [2]string{"Email", asc}) + "\n" +
			"\t_ = gen.ListUsersSortOrder[runtime.OrderKeyFree, runtime.OrderKeyFree, runtime.OrderKeyFree](o) // DUP\n",
		"convert1": "\to := gen1.ListUsersSortByEmail(gen1.NewListUsersSortOrder(), runtime.Asc)\n" +
			"\t_ = gen1.ListUsersSortOrder[runtime.OrderKeyFree](o) // DUP\n",
		// The one-key block's function has no type parameters, so the
		// refusal there is an assignability error, not failed inference.
		"onekey": "\to := gen1.ListUsersSortByEmail(gen1.NewListUsersSortOrder(), runtime.Asc)\n" +
			"\t_ = gen1.ListUsersSortByEmail(o, runtime.Desc) // DUP\n",
	}
	pkgs := map[string]map[string][]byte{
		"gen":  generateOrderChain(t, "created_at", "email", "id"),
		"gen1": generateOrderChain(t, "email"),
	}
	wantLine := map[string]int{}
	for name, body := range cases {
		src := head + body + "}\n"
		if name == "onekey" || name == "convert1" {
			src = strings.Replace(src, "\"sqletchgen/gen\"", "gen1 \"sqletchgen/gen1\"", 1)
		}
		pkgs[name] = map[string][]byte{"main.go": []byte(src)}
		wantLine[name] = 1 + strings.Count(src[:strings.Index(src, "// DUP")], "\n")
	}
	// The control: the same calls without the repeat must build, or the
	// failures below prove nothing about duplicates.
	pkgs["once"] = map[string][]byte{"main.go": []byte(head + "\t_ = " +
		orderChainExpr("gen", [2]string{"ID", desc}, [2]string{"Email", asc}, [2]string{"CreatedAt", desc}) + ".Keys()\n}\n")}

	dir := scratchModule(t, pkgs)
	if out, err := goInModule(dir, "build", "-o", os.DevNull, "./gen", "./gen1", "./once"); err != nil {
		t.Fatalf("selecting each key once must build: %v\n%s", err, out)
	}
	for name := range cases {
		out, err := goInModule(dir, "build", "-o", os.DevNull, "./"+name)
		if err == nil {
			t.Errorf("%s: a key selected twice compiled", name)
			continue
		}
		at := fmt.Sprintf("%s/main.go:%d:", name, wantLine[name])
		// A refused call names the state the chain is in; a refused
		// conversion says "cannot convert".
		why := "OrderKeyUsed"
		if strings.HasPrefix(name, "convert") {
			why = "cannot convert"
		}
		if !strings.Contains(string(out), at) || !strings.Contains(string(out), why) {
			t.Errorf("%s: want a type error at %s saying %q, got:\n%s", name, at, why, out)
		}
		if n := strings.Count(string(out), "main.go:"); n != 1 {
			t.Errorf("%s: want exactly one error, got %d:\n%s", name, n, out)
		}
	}
}

// Equivalence (design 27 §4.3): for every permutation of every subset
// of the keys and every direction assignment, the chain yields the
// slice a caller would have written from the constants, and
// runtime.OrderSeq accepts it. The expectation is spelled from the
// constant NAMES, so it does not restate how the chain computes
// elements. The program runs inside the generated module because a
// chain's type differs per call sequence: the cases have to be source.
//
// The 64-key package is the block limit (runtime.MaxOrderKeys): it
// must build and run in ordinary time. A chain made of methods did not
// (the compiler instantiated 2^n states), so the deadline is part of
// the claim.
func TestGenerate_OrderChainMatchesSlice(t *testing.T) {
	keys := []string{"CreatedAt", "Email", "ID"}
	var cases strings.Builder
	n := 0
	var walk func(seq []int, used int)
	walk = func(seq []int, used int) {
		for dirs := 0; dirs < 1<<len(seq); dirs++ {
			var steps [][2]string
			want := ""
			for i, k := range seq {
				dir := "Asc"
				if dirs&(1<<i) != 0 {
					dir = "Desc"
				}
				steps = append(steps, [2]string{keys[k], "runtime." + dir})
				want += "gen.ListUsersSort" + keys[k] + dir + ", "
			}
			chain := orderChainExpr("gen", steps...)
			fmt.Fprintf(&cases, "\tcheck(%q, %s.Keys(), []gen.ListUsersSortKey{%s})\n", chain, chain, want)
			n++
		}
		for k := range keys {
			if used&(1<<k) == 0 {
				walk(append(seq[:len(seq):len(seq)], k), used|1<<k)
			}
		}
	}
	walk(nil, 0)
	if n != 1+3*2+6*4+6*8 {
		t.Fatalf("enumerated %d selections, want 79", n)
	}

	// All 64 keys, last key first, directions alternating from Desc.
	var steps64 [][2]string
	keys64 := make([]string, runtime.MaxOrderKeys)
	for i := range keys64 {
		keys64[i] = fmt.Sprintf("k%d", i)
	}
	for i := runtime.MaxOrderKeys - 1; i >= 0; i-- {
		dir := "runtime.Asc"
		if i%2 == 1 {
			dir = "runtime.Desc"
		}
		steps64 = append(steps64, [2]string{fmt.Sprintf("K%d", i), dir})
	}

	main := `package main

import (
	"fmt"
	"os"
	"slices"

	"sqletchgen/gen"
	gen64 "sqletchgen/gen64"

	"github.com/moznion/go-sqletch/runtime"
)

var failed bool

func fail(format string, args ...any) {
	failed = true
	fmt.Printf(format+"\n", args...)
}

func check(name string, got, want []gen.ListUsersSortKey) {
	if !slices.Equal(got, want) {
		fail("%s = %v, want %v", name, got, want)
	}
	if _, err := runtime.OrderSeq(got, 3); err != nil {
		fail("%s: OrderSeq refused %v: %v", name, got, err)
	}
}

func main() {
` + cases.String() + `
	// No key selected is the nil slice: the query falls back to @default.
	if k := gen.NewListUsersSortOrder().Keys(); k != nil {
		fail("empty chain = %#v, want nil", k)
	}

	// A chain is a value: continuing one prefix twice gives two
	// independent selections, and neither changes the prefix.
	prefix := gen.ListUsersSortByEmail(gen.NewListUsersSortOrder(), runtime.Asc)
	a := gen.ListUsersSortByID(prefix, runtime.Asc).Keys()
	b := gen.ListUsersSortByCreatedAt(prefix, runtime.Desc).Keys()
	check("prefix then ID", a, []gen.ListUsersSortKey{gen.ListUsersSortEmailAsc, gen.ListUsersSortIDAsc})
	check("prefix then CreatedAt", b, []gen.ListUsersSortKey{gen.ListUsersSortEmailAsc, gen.ListUsersSortCreatedAtDesc})
	check("prefix", prefix.Keys(), []gen.ListUsersSortKey{gen.ListUsersSortEmailAsc})

	// Keys hands out a copy: writing to it does not reach the chain.
	got := prefix.Keys()
	got[0] = gen.ListUsersSortIDDesc
	check("prefix after a write to its Keys()", prefix.Keys(), []gen.ListUsersSortKey{gen.ListUsersSortEmailAsc})

	// An intermediate chain's type can be written out.
	var named gen.ListUsersSortOrder[runtime.OrderKeyFree, runtime.OrderKeyUsed, runtime.OrderKeyFree] = prefix
	check("named", named.Keys(), []gen.ListUsersSortKey{gen.ListUsersSortEmailAsc})

	all := ` + orderChainExpr("gen64", steps64...) + `.Keys()
	if len(all) != 64 || all[0] != gen64.ListUsersSortK63Desc || all[63] != gen64.ListUsersSortK0Asc {
		fail("64-key chain = %v", all)
	}
	if _, err := runtime.OrderSeq(all, 64); err != nil {
		fail("64-key chain: %v", err)
	}

	if failed {
		os.Exit(1)
	}
}
`

	dir := scratchModule(t, map[string]map[string][]byte{
		"gen":   generateOrderChain(t, "created_at", "email", "id"),
		"gen64": generateOrderChain(t, keys64...),
	})
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(main), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), orderChainBuildDeadline)
	defer cancel()
	out, err := goInModuleContext(ctx, dir, "run", ".")
	if ctx.Err() != nil {
		t.Fatalf("the generated module did not build and run within %v: the 64-key chain must compile in time linear in the key count\n%s",
			orderChainBuildDeadline, out)
	}
	if err != nil {
		t.Fatalf("chain and slice disagree: %v\n%s", err, out)
	}
}

// orderChainBuildDeadline bounds the build of the 64-key package. An
// ordinary build takes seconds; the exponential one it guards against
// does not finish.
const orderChainBuildDeadline = 3 * time.Minute
