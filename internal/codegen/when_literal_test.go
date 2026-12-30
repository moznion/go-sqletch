package codegen

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/rules"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

// whenLiterals are the @when literals every parameter type is compared
// with: one per kind, plus integers on both sides of each Go integer
// type's upper bound.
var whenLiterals = []string{
	"'a'", "true", "0", "1",
	"127", "128", "255", "256",
	"32767", "32768", "65535", "65536",
	"2147483647", "2147483648", "4294967295", "4294967296",
	"9223372036854775807",
}

// A @when parameter that also binds in SQL takes the SQL type's Go
// type, and the generated guard compares that field with the literal.
// rules.CheckWhenLiterals must accept exactly the (type, literal) pairs
// whose generated code compiles: the Go compiler is the judge, for every
// parameter type of the three dialects.
func TestWhenLiteralAgreement_MatchesGoBuild(t *testing.T) {
	type dialectCase struct {
		pkg     string
		opts    Options
		tm      dialect.TypeMap
		profile dialect.LexerProfile
		types   []dialect.TypeRef
		colType dialect.TypeRef
	}
	byName := func(tm interface {
		TypeByName(string) (dialect.TypeRef, bool)
	}, names ...string) []dialect.TypeRef {
		var out []dialect.TypeRef
		for _, n := range names {
			tr, ok := tm.TypeByName(n)
			if !ok {
				t.Fatalf("unknown type name %q", n)
			}
			out = append(out, tr)
		}
		return out
	}
	// PostgreSQL: every OID the static TypeMap knows (built-in OIDs are
	// below 16384), plus one it does not (point, 600).
	var pgTypes []dialect.TypeRef
	for oid := uint32(1); oid < 16384; oid++ {
		if _, ok := (postgres.TypeMap{}).GoType(oid); ok || oid == 600 {
			pgTypes = append(pgTypes, dialect.TypeRef{OID: oid, Name: fmt.Sprintf("oid%d", oid)})
		}
	}
	if len(pgTypes) < 30 {
		t.Fatalf("PostgreSQL TypeMap enumeration found only %d types", len(pgTypes))
	}
	mysqlNames := []string{"tinyint", "boolean", "smallint", "mediumint", "int", "bigint",
		"tinyint unsigned", "smallint unsigned", "mediumint unsigned", "int unsigned", "bigint unsigned",
		"float", "double", "decimal", "varchar(16)", "char(4)", "text", "tinytext", "mediumtext", "longtext",
		"blob", "tinyblob", "mediumblob", "longblob", "varbinary(8)", "binary(8)",
		"date", "datetime", "timestamp", "time", "year", "json", "bit", "enum", "set"}
	sqliteNames := []string{"integer", "real", "text", "blob", "numeric", "boolean", "datetime", "date"}

	cases := []dialectCase{
		{"genpg", Options{Package: "genpg"}, postgres.TypeMap{}, postgres.Profile{}, pgTypes,
			dialect.TypeRef{OID: 20, Name: "int8"}},
		{"genmysql", Options{Package: "genmysql", Style: runtime.StyleQuestion, Explain: runtime.ExplainMySQL},
			mysql.TypeMap{}, mysql.Profile{}, byName(mysql.TypeMap{}, mysqlNames...), byName(mysql.TypeMap{}, "bigint")[0]},
		{"gensqlite", Options{Package: "gensqlite", Style: runtime.StyleQuestion, Explain: runtime.ExplainSQLite},
			sqlite.TypeMap{}, sqlite.Profile{}, byName(sqlite.TypeMap{}, sqliteNames...), byName(sqlite.TypeMap{}, "integer")[0]},
	}

	pkgs := map[string]map[string][]byte{}
	// want[pkg/file] = the rule accepts the pair that file was generated from.
	want := map[string]bool{}
	about := map[string]string{}
	accepted, rejected := 0, 0
	for _, dc := range cases {
		var inputs []QueryInput
		agrees := map[string]bool{}
		desc := map[string]string{}
		n := 0
		for _, tr := range dc.types {
			for _, lit := range whenLiterals {
				name := fmt.Sprintf("Q%d", n)
				n++
				src := "-- name: " + name + " :many\nSELECT t.id FROM t\nWHERE t.c = :m\n@when(m = " + lit +
					")\n  AND t.id > 0\n@end\n;\n"
				f, sd := template.NewScanner(dc.profile).ScanFile("t.sql", []byte(src))
				if len(sd) != 0 {
					t.Fatalf("scan %s: %+v", src, sd)
				}
				q := f.Queries[0]
				types := map[string]dialect.TypeRef{"m": tr}
				ok := len(rules.CheckWhenLiterals(q, dc.tm, types, false)) == 0
				goType, mapped := dc.tm.GoType(tr.OID)
				if !mapped {
					// No Go type: codegen refuses the parameter itself
					// (SQLETCH311), so there is nothing to build; the
					// rule must not accept it either.
					if ok {
						t.Errorf("%s: %s has no Go type but @when(m = %s) is accepted", dc.pkg, tr.Name, lit)
					}
					continue
				}
				agrees[name] = ok
				desc[name] = fmt.Sprintf("%s (Go %s) vs %s", tr.Name, goType.Name, lit)
				inputs = append(inputs, QueryInput{
					Q: q, Frags: BuildFrags(dc.profile, q),
					Columns:    []dialect.ColumnDesc{{Name: "id", Type: dc.colType}},
					Nullable:   []bool{false},
					ParamTypes: types,
				})
			}
		}
		files, diags := Generate(dc.opts, dc.tm, inputs)
		if diagnostics.HasErrors(diags) {
			t.Fatalf("%s: generate: %+v", dc.pkg, diags)
		}
		pkgs[dc.pkg] = files
		method := regexp.MustCompile(`(?m)^func \(q \*Queries\) (Q\d+)\(`)
		for file, content := range files {
			m := method.FindSubmatch(content)
			if m == nil {
				continue
			}
			key := dc.pkg + "/" + file
			want[key] = agrees[string(m[1])]
			about[key] = desc[string(m[1])]
			if want[key] {
				accepted++
			} else {
				rejected++
			}
		}
	}
	if accepted < 50 || rejected < 50 {
		t.Fatalf("the matrix must exercise both verdicts: %d accepted, %d rejected", accepted, rejected)
	}

	// -e: report every error, not the first ten.
	out, _ := goBuildGenerated(t, pkgs, "-e")
	broken := map[string]bool{}
	loc := regexp.MustCompile(`(?m)^(?:\./)?(gen\w+/[\w.]+\.go):\d+`)
	for _, m := range loc.FindAllStringSubmatch(string(out), -1) {
		broken[m[1]] = true
	}
	for key := range broken {
		if _, known := want[key]; !known {
			t.Fatalf("build error outside the query files (%s):\n%s", key, out)
		}
	}
	var keys []string
	for key := range want {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var wrong []string
	for _, key := range keys {
		switch {
		case want[key] && broken[key]:
			wrong = append(wrong, "accepted but does not compile: "+about[key]+" ["+key+"]")
		case !want[key] && !broken[key]:
			wrong = append(wrong, "rejected but compiles: "+about[key]+" ["+key+"]")
		}
	}
	if len(wrong) > 0 {
		t.Fatalf("the @when literal rule and the Go compiler disagree on %d pairs:\n%s\n----\n%s",
			len(wrong), strings.Join(wrong, "\n"), out)
	}
}

// The guards a template can put on a parameter, judged by the Go
// compiler: whatever rules.CheckLexical and rules.CheckWhenLiterals
// accept must build, and what they refuse for want of a params-struct
// field must not (a parameter bound only inside @predicate bodies is a
// constructor argument).
func TestWhenGuardPlacement_MatchesGoBuild(t *testing.T) {
	int8T, textT, float8T := dialect.TypeRef{OID: 20, Name: "int8"}, dialect.TypeRef{OID: 25, Name: "text"},
		dialect.TypeRef{OID: 701, Name: "float8"}
	const tree = "  AND @filter-tree!(scope)\n@predicate(nm)\nt.name = :s\n@end\n"
	cases := []struct {
		pkg, body string
		types     map[string]dialect.TypeRef
	}{
		{"predwhen", "WHERE TRUE\n" + tree + "@when(s = 'a')\n  AND t.id > 0\n@end\n", map[string]dialect.TypeRef{"s": textT}},
		{"predpresent", "WHERE TRUE\n" + tree + "@if-present(s)\n  AND t.id > 0\n@endif\n", map[string]dialect.TypeRef{"s": textT}},
		{"predplain", "WHERE TRUE\n" + tree + "@when(mode = 'a')\n  AND t.id > 0\n@end\n", map[string]dialect.TypeRef{"s": textT}},
		{"casebound", "WHERE TRUE\n@when(m = 1)\n  AND t.id > 0\n@end\n@choose(sort)\n@case(shifted)\nORDER BY t.id + :m\n@default\nORDER BY t.id\n@end\n",
			map[string]dialect.TypeRef{"m": int8T}},
		{"annotated", "WHERE TRUE\n@when(mode = 1)\n  AND t.id > 0\n@end\n", map[string]dialect.TypeRef{"mode": float8T}},
		{"annotatedbad", "WHERE TRUE\n@when(mode = 1)\n  AND t.id > 0\n@end\n", map[string]dialect.TypeRef{"mode": textT}},
		{"control", "WHERE TRUE\n@when(mode = 1)\n  AND t.id > 0\n@end\n", nil},
	}
	pkgs := map[string]map[string][]byte{}
	want := map[string]bool{}
	for _, c := range cases {
		q := scanOne(t, "-- name: Q :many\nSELECT t.id FROM t\n"+c.body+";\n")
		diags := rules.CheckLexical(postgres.Profile{}, q)
		diags = append(diags, rules.CheckWhenLiterals(q, postgres.TypeMap{}, c.types, false)...)
		want[c.pkg] = !diagnostics.HasErrors(diags)
		files, gd := Generate(Options{Package: c.pkg}, postgres.TypeMap{}, []QueryInput{{
			Q: q, Frags: BuildFrags(postgres.Profile{}, q),
			Columns:    []dialect.ColumnDesc{{Name: "id", Type: int8T}},
			Nullable:   []bool{false},
			ParamTypes: c.types,
		}})
		if diagnostics.HasErrors(gd) {
			t.Fatalf("%s: generate: %+v", c.pkg, gd)
		}
		pkgs[c.pkg] = files
	}
	if !want["predplain"] || !want["casebound"] || !want["annotated"] || !want["control"] {
		t.Fatalf("legal placements refused: %+v", want)
	}
	out, _ := goBuildGenerated(t, pkgs, "-e")
	broken := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^(?:\./)?(\w+)/[\w.]+\.go:\d+`).FindAllStringSubmatch(string(out), -1) {
		broken[m[1]] = true
	}
	for _, c := range cases {
		if want[c.pkg] == broken[c.pkg] {
			t.Errorf("%s: accepted by the rules = %v, compiles = %v\n%s", c.pkg, want[c.pkg], !broken[c.pkg], out)
		}
	}
}
