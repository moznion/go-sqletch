package template

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

var (
	pgProfile     = postgres.Profile{}
	mysqlProfile  = mysql.Profile{}
	sqliteProfile = sqlite.Profile{}
	allProfiles   = []dialect.LexerProfile{pgProfile, mysqlProfile, sqliteProfile}
)

// Around a construct the composed text can have no white space: an
// inactive fragment emits nothing, and a body is trimmed. Two tokens
// that touch there must stay two tokens in every shape.
func TestScan_TokensJoinedAroundAConstructAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		profiles []dialect.LexerProfile
		src      string
	}{
		"guard off, names": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> r@if-present(q) AND d.t = :q @endifAND d.u = 1\n"},
		"guard off, join": {allProfiles,
			"SELECT o.id FROM orders o@if-present(a) JOIN t ON (t.id = :a) @endifLEFT JOIN u ON u.id = o.id\n"},
		"guard off, @when": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> r@when(q = 1) AND d.t = 2 @endAND d.u = 1\n"},
		"guard off, number": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> 1@if-present(q) AND d.t = :q @endifAND d.u = 1\n"},
		"guard off, number ending in a dot": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> 1.@if-present(q) AND d.t = :q @endifAND d.u = 1\n"},
		"guard off, placeholder": {[]dialect.LexerProfile{pgProfile},
			"SELECT d.id FROM d WHERE d.s <> :s@if-present(q) AND d.t = :q @endifAND d.u = 1\n"},
		"string continued behind a newline": {[]dialect.LexerProfile{pgProfile},
			"SELECT E'a'\n@choose(m)@case(a)'b'@case(b)'c'@end AS n FROM d\n"},
		"two guards off": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> r@if-present(q) AND d.t = :q @endif@if-present(p) AND d.v = :p @endifAND d.u = 1\n"},
		"guard on, join body": {allProfiles,
			"SELECT o.id FROM orders o\n@if-present(a) JOIN t ON t.id = o.a @endifLEFT JOIN u ON u.id = o.id\n"},
		"case body": {allProfiles,
			"SELECT @choose(m) @case(a) d.x @case(b) (d.y) @endAS n FROM d\n"},
		"default body": {allProfiles,
			"SELECT @choose(m) @case(a) (d.x) @default d.y @endAS n FROM d\n"},
		"sort key": {allProfiles,
			"SELECT d.id FROM d @order-by(s) @key(a) (d.x) @key(b) d.y @endLIMIT 5\n"},
		"descending sort key": {allProfiles,
			"SELECT d.id FROM d @order-by(s) @key(a) (d.x) @endLIMIT 5\n"},
		"sort default": {allProfiles,
			"SELECT d.id FROM d @order-by(s) @key(a) (d.x) @default ORDER BY d.id @endLIMIT 5\n"},
		"empty tree": {allProfiles,
			"SELECT d.id FROM d WHERE TRUE AND @filter-tree(f) @predicate(a) d.x = 1 @endORDER BY d.id\n"},
		"empty tree, AND before": {allProfiles,
			"SELECT d.id FROM d WHERE TRUE AND@filter-tree(f) @predicate(a) d.x = 1 @end\n"},
		"@in behind a name": {[]dialect.LexerProfile{mysqlProfile, sqliteProfile},
			"SELECT d.id FROM d WHERE d.x = m@in(:ids)\n"},
		"parameter behind a case": {[]dialect.LexerProfile{pgProfile},
			"SELECT @choose(m) @case(x) foo @case(y) bar @end:a FROM d\n"},
		"parameter behind a case that ends in $": {[]dialect.LexerProfile{pgProfile},
			"SELECT @choose(m) @case(x) $ @case(y) bar @end:a FROM d\n"},
		"one guard, both off": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> r@if-present(q) AND d.t = :q @endif@if-present(q) AND d.v = :q @endifAND d.u = 1\n"},
		"a guard that implies another, off": {[]dialect.LexerProfile{pgProfile},
			"UPDATE d SET a = 1 @if-present(q), b = :q@endif@if-present(q, r), c = (:q + :r)@endifWHERE id = 1\n"},
		"@when, another value": {[]dialect.LexerProfile{pgProfile},
			"UPDATE d SET a = 1 @when(m = 'a'), b = :q@end@when(m = 'b'), c = (:q)@endWHERE id = 1\n"},
		"@when, a value between two others": {[]dialect.LexerProfile{pgProfile},
			"UPDATE d SET a = 1 @when(m != 'a'), b = :q@end@when(m = 'b'), c = (:q)@endWHERE id = 1\n"},
		"@when, a boolean and its opposite": {[]dialect.LexerProfile{pgProfile},
			"UPDATE d SET a = 1 @when(m = true), b = :q@end@when(m = false), c = (:q)@endWHERE id = 1\n"},
	} {
		src := "-- name: Q :many\n" + tc.src
		for _, p := range tc.profiles {
			diags := scanProfile(t, p, src)
			if !slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool {
				return d.Code == diagnostics.CodeConstructGrammar && strings.Contains(d.Message, "some shape of this query joins") &&
					strings.HasPrefix(src[d.Span.Start:], "@")
			}) {
				t.Errorf("%s (%T): want %s, got %v:\n%s", name, p, diagnostics.CodeConstructGrammar, diags, src)
			}
		}
	}
}

// White space on one side is enough, and so is a token that joins
// nothing; the composed text of these templates is what it was.
func TestScan_ConstructsTouchingTheirNeighboursAreAccepted(t *testing.T) {
	for name, tc := range map[string]struct {
		profiles []dialect.LexerProfile
		src      string
	}{
		"space before": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> r @if-present(q)AND d.t = :q@endifAND d.u = 1\n"},
		"space after": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> r@if-present(q)AND d.t = :q@endif AND d.u = 1\n"},
		"parenthesis before": {allProfiles,
			"SELECT d.id FROM d WHERE (d.s <> r)@if-present(q)AND d.t = :q@endifAND d.u = 1\n"},
		"string before": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> 'r'@if-present(q)AND d.t = :q@endifAND d.u = 1\n"},
		"comment between": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> r/**/@if-present(q)AND d.t = :q@endifAND d.u = 1\n"},
		"comment after": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> r@if-present(q)AND d.t = :q@endif/**/AND d.u = 1\n"},
		"placeholder before a word": {[]dialect.LexerProfile{mysqlProfile, sqliteProfile},
			"SELECT d.id FROM d WHERE d.s <> :s@if-present(q)AND d.t = :q@endifAND d.u = 1\n"},
		"end of statement": {allProfiles,
			"SELECT d.id FROM d WHERE d.s <> r@if-present(q)AND d.t = :q@endif;\n"},
		"list items": {allProfiles,
			"INSERT INTO d (a@if-present(q), b@endif) VALUES (1@if-present(q), :q@endif)\n"},
		"clause constructs": {allProfiles,
			"SELECT d.id FROM d@choose(g)@case(a)GROUP BY d.id@end@order-by(s)@key(a)d.x@end\n"},
		"case bodies": {allProfiles,
			"SELECT d.id,@choose(m)@case(a)d.x@case(b)1@end,d.z FROM d\n"},
		"@in": {allProfiles,
			"SELECT d.id FROM d WHERE (d.x)@in(:ids)AND d.y = 1\n"},
		"one guard, on and off at once": {allProfiles,
			"UPDATE d SET a = 1 @if-present(q), b = :q@endif@if-present(q), c = (:q)@endifWHERE id = 1\n"},
		"one guard, a name behind it": {allProfiles,
			"UPDATE d SET a = 1 @if-present(q), b = d.q + :q + d.b@endif@if-present(q), c = (:q)@endifWHERE id = 1\n"},
		"a guard that is implied": {allProfiles,
			"UPDATE d SET a = 1 @if-present(q, r), b = :q + :r + d.b@endif@if-present(q), c = (:q)@endifWHERE id = 1\n"},
		"two guards that imply the one between": {allProfiles,
			"UPDATE d SET a = 1 @if-present(q), b = :q + d.b@endif@if-present(r), c = (:r)@endif@if-present(q), e = (:q)@endifWHERE id = 1\n"},
		"@when, one value": {allProfiles,
			"UPDATE d SET a = 1 @when(m = 'a'), b = d.b@end@when(m = 'a'), c = (2)@endWHERE id = 1\n"},
		"@when, a value that decides another": {allProfiles,
			"UPDATE d SET a = 1 @when(m = 'a'), b = d.b@end@when(m != 'b'), c = (2)@endWHERE id = 1\n"},
		"@when, every boolean": {allProfiles,
			"UPDATE d SET a = (1) @when(m = true), b = (d.b)@end, c = r@when(m = true), e = (1)@end@when(m = false), g = (2)@endWHERE id = 1\n"},
		"introducer": {[]dialect.LexerProfile{mysqlProfile},
			"SELECT @choose(m)@case(a)_utf8mb4@case(b)y@end'AB' FROM d\n"},
		"@in behind a name": {[]dialect.LexerProfile{pgProfile},
			"SELECT d.id FROM d WHERE d.x@in(:ids)\n"},
	} {
		for _, p := range tc.profiles {
			if diags := scanProfile(t, p, "-- name: Q :many\n"+tc.src); diagnostics.HasErrors(diags) {
				t.Errorf("%s (%T): unexpected diagnostics %v:\n%s", name, p, diags, tc.src)
			}
		}
	}
}
