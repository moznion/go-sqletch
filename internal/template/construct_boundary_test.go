package template

import (
	"regexp"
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

// wordGoesOn finds an end marker with a letter, a digit or a dot directly
// behind it. On MySQL and SQLite that can be a variable (`@endifAND`), so
// there these tests ask for no more than a refusal where one is due.
var wordGoesOn = regexp.MustCompile(`@end(if)?[0-9A-Za-z_$.]`)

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
		"guard off, number ending in a dot": {[]dialect.LexerProfile{pgProfile, sqliteProfile},
			"SELECT d.id FROM d WHERE d.s <> 1.@if-present(q) AND d.t = :q @endifAND d.u = 1\n"},
		"guard off, decimal": {[]dialect.LexerProfile{pgProfile, sqliteProfile},
			"SELECT d.id FROM d WHERE d.s <> 1.5@if-present(q) AND d.t = :q @endifAND d.u = 1\n"},
		"guard off, exponent": {[]dialect.LexerProfile{pgProfile, sqliteProfile},
			"SELECT d.id FROM d WHERE d.s <> 1e5@if-present(q) AND d.t = :q @endifAND d.u = 1\n"},
		"decimal before an E": {[]dialect.LexerProfile{mysqlProfile},
			"SELECT @choose(m)@case(a)1.5@case(b)d.x@endELSE_ FROM d\n"},
		"column named by digits": {[]dialect.LexerProfile{mysqlProfile},
			"SELECT d.id FROM d WHERE d.s <> d.1@if-present(q) AND d.t = :q @endifAND d.u = 1\n"},
		"name before a dot and a digit": {[]dialect.LexerProfile{mysqlProfile},
			"SELECT @choose(m)@case(a)d@case(b)e@end.5 FROM d\n"},
		"name that starts an exponent": {allProfiles,
			"SELECT @choose(m)@case(a)1e@case(b)2@end+5 FROM d\n"},
		"user variable before a dot": {[]dialect.LexerProfile{mysqlProfile},
			"SELECT @choose(m)@case(a)@v@case(b)2@end.x FROM d\n"},
		"exponent before a dollar quote": {[]dialect.LexerProfile{pgProfile},
			"SELECT @choose(m)@case(a)1e5@case(b)2@end$x$a$x$ FROM d\n"},
		"guard off, placeholder": {[]dialect.LexerProfile{pgProfile, mysqlProfile},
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
			if p != pgProfile && wordGoesOn.MatchString(src) && diagnostics.HasErrors(diags) {
				continue
			}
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
		"decimal before a word": {[]dialect.LexerProfile{mysqlProfile},
			"SELECT d.id FROM d WHERE d.s <> 1.5@if-present(q)AND d.t = :q@endifAND d.u = 1\n"},
		"decimal that ends in a dot before a word": {[]dialect.LexerProfile{mysqlProfile},
			"SELECT d.id FROM d WHERE d.s <> 1.@if-present(q)AND d.t = :q@endifAND d.u = 1\n"},
		"exponent before a word": {[]dialect.LexerProfile{mysqlProfile},
			"SELECT d.id FROM d WHERE d.s <> 1e5@if-present(q)AND d.t = :q@endifAND d.u = 1\n"},
		"qualified names of digits": {allProfiles,
			"SELECT @choose(m)@case(a)d.x1@case(b)s.d.x1@end+1, @choose(n)@case(a)d.x1@case(b)s.d.x1@end FROM d\n"},
		"columns named by digits": {[]dialect.LexerProfile{mysqlProfile},
			"SELECT @choose(m)@case(a)d.1@case(b)s.d.1@case(c)s.1.1@end+1, d.1 @choose(n)@case(a)+ d.1@case(b)- s.1.1@end FROM d WHERE d.1 @if-present(q)AND d.1 = :q@endif\n"},
		"hex literal before a string": {[]dialect.LexerProfile{mysqlProfile},
			"SELECT @choose(m)@case(a)x'41'@case(b)(d.x)@end'AB' FROM d\n"},
		"table name before its column": {allProfiles,
			"SELECT @choose(m)@case(a)d@case(b)e@end.x FROM d, e\n"},
		"placeholder before a word": {[]dialect.LexerProfile{sqliteProfile},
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
			if p != pgProfile && wordGoesOn.MatchString(tc.src) {
				continue
			}
			if diags := scanProfile(t, p, "-- name: Q :many\n"+tc.src); diagnostics.HasErrors(diags) {
				t.Errorf("%s (%T): unexpected diagnostics %v:\n%s", name, p, diags, tc.src)
			}
		}
	}
}

// The weaver writes a WHERE behind text that a clause construct followed.
func TestWordWouldJoin(t *testing.T) {
	for _, tc := range []struct {
		profile dialect.LexerProfile
		text    string
		want    bool
	}{
		{pgProfile, "FROM orders", true}, {mysqlProfile, "FROM orders", true}, {sqliteProfile, "FROM orders", true},
		{pgProfile, "FROM orders ", false}, {pgProfile, "ON (TRUE)", false}, {pgProfile, "", false},
		{pgProfile, "ON u.id = :p", true}, {mysqlProfile, "ON u.id = :p", true}, {sqliteProfile, "ON u.id = :p", false},
		{pgProfile, "ON u.id = 1.5", true}, {mysqlProfile, "ON u.id = 1.5", false}, {sqliteProfile, "ON u.id = 1.5", true},
		{mysqlProfile, "ON u.id = u.1", true},
	} {
		if got := WordWouldJoin(tc.profile, tc.text); got != tc.want {
			t.Errorf("%T: %q: got %v, want %v", tc.profile, tc.text, got, tc.want)
		}
	}
}
