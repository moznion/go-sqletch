package cli

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// The warm/cold property (testing.md §7.8): what a run reports and
// writes is a function of the project's files. A project that reached
// its present state through edits, with the committed cache and the
// generated files of every earlier state still in place, must come out
// exactly like a fresh checkout of that state.
//
// The expectation is the cold run itself: same code, no history. What
// the comparison can therefore find is state that leaks from one run
// into the next — a stale oracle entry served as a hit, a catalog that
// is not re-taken, a generated file or cache entry that outlives its
// query, a diagnostic that only a connected run reports.

// ---- the project, as a small state ----

const (
	numSchemas  = 4
	numPolicies = 4
)

var wcSchemas = [numSchemas]string{
	// 0: the base.
	`CREATE TABLE users (id INTEGER PRIMARY KEY, status TEXT NOT NULL, note TEXT);
CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL, user_id INTEGER, amount INTEGER NOT NULL);
`,
	// 1: orders.amount may be NULL: generated types change.
	`CREATE TABLE users (id INTEGER PRIMARY KEY, status TEXT NOT NULL, note TEXT);
CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL, user_id INTEGER, amount INTEGER);
`,
	// 2: users.note is gone: a query that reads it no longer prepares.
	`CREATE TABLE users (id INTEGER PRIMARY KEY, status TEXT NOT NULL);
CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL, user_id INTEGER, amount INTEGER NOT NULL);
`,
	// 3: a view over orders: the catalog records what it reads.
	`CREATE TABLE users (id INTEGER PRIMARY KEY, status TEXT NOT NULL, note TEXT);
CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL, user_id INTEGER, amount INTEGER NOT NULL);
CREATE VIEW big_orders AS SELECT o.id, o.tenant_id, o.amount FROM orders AS o WHERE o.amount > 100;
`,
}

var wcPolicies = [numPolicies]string{
	"",
	`policies:
  - name: tenant
    tables: [orders]
    predicate: "{}.tenant_id = :tenant_id"
    param:
      name: tenant_id
      type: integer
`,
	`policies:
  - name: tenant
    tables: [orders]
    predicate: "{}.tenant_id = :tenant_id"
    applies_to: [select]
    param:
      name: tenant_id
      type: integer
`,
	`policies:
  - name: active
    tables: [users]
    predicate: "{}.status <> 'gone'"
  - name: tenant
    tables: [orders, big_orders]
    predicate: "{}.tenant_id = :tenant_id"
    param:
      name: tenant_id
      type: integer
`,
}

// wcQueries: each query has two texts, so that a step can edit one.
// Several are refused in some states; a refused state is part of the
// space (its diagnostics are compared, and the next state must recover).
var wcQueries = [][2]string{
	{`-- name: ListUsers :many
-- @param status: text
SELECT u.id, u.status FROM users AS u WHERE u.status = :status;
`, `-- name: ListUsers :many
-- @param status: text
-- @param after: integer
SELECT u.id, u.status FROM users AS u WHERE u.status = :status AND u.id > :after;
`},
	{`-- name: UserNote :maybe-one
-- @param id: integer
SELECT u.id, u.note FROM users AS u WHERE u.id = :id;
`, `-- name: UserNote :maybe-one
-- @param id: integer
SELECT u.note, u.status FROM users AS u WHERE u.id = :id;
`},
	{`-- name: OrdersFiltered :many
-- @param min: integer
SELECT o.id, o.amount FROM orders AS o
WHERE TRUE

@if-present(min)
  AND o.amount >= :min
@endif
;
`, `-- name: OrdersFiltered :many
-- @param min: integer
-- @param uid: integer
SELECT o.id, o.amount, o.user_id FROM orders AS o
WHERE TRUE

@if-present(min)
  AND o.amount >= :min
@endif

@if-present(uid)
  AND o.user_id = :uid
@endif
;
`},
	{`-- name: OrdersWithUser :many
SELECT o.id, o.amount, u.status FROM orders AS o LEFT JOIN users AS u ON u.id = o.user_id;
`, `-- name: OrdersWithUser :many
SELECT o.id, u.id AS uid, u.note FROM users AS u JOIN orders AS o ON u.id = o.user_id;
`},
	{`-- name: BigOrders :many
SELECT b.id, b.amount FROM big_orders AS b;
`, `-- name: BigOrders :many
SELECT o.id, o.amount FROM orders AS o WHERE o.amount > 100;
`},
	{`-- name: CountOrders :one
SELECT count(*) AS n FROM orders AS o;
`, `-- name: CountOrders :one
-- @column n: integer
SELECT count(*) AS n FROM orders AS o;
`},
	{`-- name: AllOrders :many
-- @policy-optout: tenant (admin listing)
SELECT o.id, o.tenant_id FROM orders AS o;
`, `-- name: AllOrders :many
SELECT o.id, o.tenant_id FROM orders AS o;
`},
	{`-- name: SetAmount :exec
-- @param amount: integer
-- @param id: integer
UPDATE orders SET amount = :amount WHERE id = :id;
`, `-- name: SetAmount :exec
-- @param id: integer
DELETE FROM orders WHERE id = :id;
`},
	{`-- name: UsersWithOrders :many
SELECT u.id FROM users AS u WHERE u.id IN (SELECT o.user_id FROM orders AS o);
`, `-- name: UsersWithOrders :many
SELECT DISTINCT u.id FROM users AS u JOIN orders AS o ON o.user_id = u.id;
`},
}

type wcState struct {
	schema, policy int
	queries        []int // per wcQueries: 0 absent, 1 or 2 = text 0 or 1
}

func (s wcState) clone() wcState {
	s.queries = slices.Clone(s.queries)
	return s
}

func (s wcState) String() string {
	return fmt.Sprintf("schema %d, policies %d, queries %v", s.schema, s.policy, s.queries)
}

func (s wcState) files() map[string]string {
	out := map[string]string{
		"db/schema.sql": wcSchemas[s.schema],
		"sqletch.yaml": `version: 1
dialect: sqlite
server_version: "3"
database:
  dsn: ":memory:"
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
cache:
  path: .sqletch/cache
` + wcPolicies[s.policy],
	}
	for i, q := range s.queries {
		if q > 0 {
			out[fmt.Sprintf("queries/q%d.sql", i)] = wcQueries[i][q-1]
		}
	}
	return out
}

// wcStep is one edit: exactly one element of the project changes.
type wcStep struct {
	what string
	to   wcState
}

// decodeWarmCold reads a starting state and up to three edits.
func decodeWarmCold(data []byte) (wcState, []wcStep) {
	pos := 0
	next := func() int {
		if pos >= len(data) {
			return 0
		}
		pos++
		return int(data[pos-1])
	}
	s := wcState{schema: next() % numSchemas, policy: next() % numPolicies, queries: make([]int, len(wcQueries))}
	for i := range s.queries {
		// Absent half of the time: with every query present, some query
		// is refused in almost every state.
		if q := next() % 6; q < 3 {
			s.queries[i] = q
		}
	}
	var steps []wcStep
	cur := s
	for range 1 + next()%3 {
		n := cur.clone()
		var what string
		switch b := next(); b % 4 {
		case 0:
			n.schema = (n.schema + 1 + (b>>2)%(numSchemas-1)) % numSchemas
			what = "schema"
		case 1:
			n.policy = (n.policy + 1 + (b>>2)%(numPolicies-1)) % numPolicies
			what = "policies"
		default:
			i := (b >> 2) % len(wcQueries)
			n.queries[i] = (n.queries[i] + 1 + (b>>6)%2) % 3
			what = fmt.Sprintf("query %d", i)
		}
		steps = append(steps, wcStep{what, n})
		cur = n
	}
	return s, steps
}

// ---- running a state ----

func writeState(t *testing.T, dir string, s wcState) {
	t.Helper()
	want := s.files()
	// A query that left the state leaves the directory.
	old, _ := filepath.Glob(filepath.Join(dir, "queries", "*.sql"))
	for _, p := range old {
		rel, _ := filepath.Rel(dir, p)
		if _, ok := want[filepath.ToSlash(rel)]; !ok {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "queries"), 0o755); err != nil {
		t.Fatal(err)
	}
	for rel, content := range want {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(p); err == nil && string(got) == content {
			continue
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// wcRun is everything a run reported and left behind, with the project
// directory's path taken out.
type wcRun struct {
	diags   []string
	errors  bool
	queries int
	offline bool
	miss    int
	gen     map[string]string
	cache   map[string]string
}

func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func runState(t *testing.T, dir string, mode Mode) wcRun {
	t.Helper()
	cfg, diags := config.Load(filepath.Join(dir, "sqletch.yaml"))
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %v", diags)
	}
	res, err := Run(context.Background(), cfg, mode, RunOptions{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	r := wcRun{queries: res.QueryCount, offline: res.Offline, miss: res.OracleMiss, errors: diagnostics.HasErrors(res.Diags)}
	for _, d := range res.Diags {
		// In the order reported: the order is part of the output.
		line := fmt.Sprintf("%s|%d|%s:%d-%d|%s|%s", d.Code, d.Severity, d.Span.File, d.Span.Start, d.Span.End, d.Message, d.Hint)
		r.diags = append(r.diags, strings.ReplaceAll(line, dir, "<dir>"))
	}
	r.gen = readTree(t, filepath.Join(dir, "gen"))
	r.cache = readTree(t, filepath.Join(dir, ".sqletch", "cache"))
	return r
}

func diffTrees(a, b map[string]string) string {
	var names []string
	for n := range a {
		names = append(names, n)
	}
	for n := range b {
		if _, ok := a[n]; !ok {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	var out []string
	for _, n := range names {
		av, aok := a[n]
		bv, bok := b[n]
		switch {
		case !aok:
			out = append(out, "only in the fresh project: "+n)
		case !bok:
			out = append(out, "only in the edited project: "+n)
		case av != bv:
			out = append(out, "differs: "+n)
		}
	}
	return strings.Join(out, "\n")
}

type wcOutcome struct {
	states, clean, refused int
	emptied                int    // accepted states without any query
	recovered              int    // a clean state right after a refused one
	kept                   int    // refused states that had generated files to keep
	trace                  []bool // per state, in order: refused?
	offlineChecks          int
	changed                map[string]int
}

// checkWarmCold walks the states. In the edited project every state is
// generated over what the earlier ones left; each is compared with a
// fresh project holding the same files.
func checkWarmCold(t *testing.T, data []byte) wcOutcome {
	t.Helper()
	start, steps := decodeWarmCold(data)
	out := wcOutcome{changed: map[string]int{}}
	warm := t.TempDir()
	prevRefused := false
	history := []string{"start: " + start.String()}
	for i, st := range append([]wcStep{{"start", start}}, steps...) {
		if i > 0 {
			history = append(history, fmt.Sprintf("edit %s: %s", st.what, st.to))
			out.changed[strings.Fields(st.what)[0]]++
		}
		where := strings.Join(history, "\n")
		writeState(t, warm, st.to)
		// What the last accepted state generated: a refused run must
		// leave it as it is.
		before := readTree(t, filepath.Join(warm, "gen"))
		got := runState(t, warm, ModeGenerate)

		cold := t.TempDir()
		writeState(t, cold, st.to)
		want := runState(t, cold, ModeGenerate)
		out.states++

		// The one thing only an edited project can report: the package of a
		// target that matches no file any more (design 07 §2.1). generate
		// names exactly the files it found, and keeps them.
		var left []string
		left, got.diags = splitLeftovers(t, got.diags, diagnostics.Warning)
		var wantLeft []string
		if want.queries == 0 && !want.errors {
			wantLeft = slices.Sorted(maps.Keys(before))
			if d := diffTrees(got.gen, before); d != "" {
				t.Fatalf("generate changed the package of no target:\n%s\n%s", d, where)
			}
		}
		if !slices.Equal(left, wantLeft) {
			t.Fatalf("reported as left over: %q, want %q\n%s", left, wantLeft, where)
		}
		if !slices.Equal(got.diags, want.diags) {
			t.Fatalf("the edited project reports\n%s\na fresh project with the same files reports\n%s\n%s",
				strings.Join(got.diags, "\n"), strings.Join(want.diags, "\n"), where)
		}
		if got.queries != want.queries {
			t.Fatalf("the edited project compiles %d queries, a fresh one %d\n%s", got.queries, want.queries, where)
		}
		if want.errors {
			// A refused run writes nothing; what the edited project
			// holds is its previous state's output.
			if len(want.gen) != 0 {
				t.Fatalf("a refused run wrote generated files: %v\n%s", want.gen, where)
			}
			// The edited project keeps the files of its last accepted
			// state, byte for byte: a failed generate neither removes nor
			// rewrites them. (The cache is not compared here: a run may
			// save entries before it reports an error.)
			if d := diffTrees(got.gen, before); d != "" {
				d = strings.NewReplacer("the fresh project", "the files before the run", "the edited project", "the files after the run").Replace(d)
				t.Fatalf("a refused run changed the generated files it found:\n%s\n%s", d, where)
			}
			if len(before) > 0 {
				out.kept++
			}
			out.refused++
			out.trace = append(out.trace, true)
			prevRefused = true
			continue
		}
		// The package of a target that matches no file any more stays
		// until a query returns (design 19 §5). Every other state is
		// compared file by file.
		if want.queries == 0 {
			out.emptied++
		} else if d := diffTrees(got.gen, want.gen); d != "" {
			t.Fatalf("generated files:\n%s\n%s", d, where)
		}
		if d := diffTrees(got.cache, want.cache); d != "" {
			t.Fatalf("committed cache:\n%s\n%s", d, where)
		}
		out.clean++
		out.trace = append(out.trace, false)
		if prevRefused {
			out.recovered++
		}
		prevRefused = false

		// The same input again, from the cache alone: a check and a
		// second generate report the same and change nothing.
		for _, mode := range []Mode{ModeCheck, ModeGenerate, ModeCheck} {
			again := runState(t, warm, mode)
			severity := diagnostics.Warning
			if mode == ModeCheck {
				severity = diagnostics.Error
			}
			left, again.diags = splitLeftovers(t, again.diags, severity)
			if !slices.Equal(left, wantLeft) {
				t.Fatalf("a repeated run (mode %d) reports as left over: %q, want %q\n%s", mode, left, wantLeft, where)
			}
			if !slices.Equal(again.diags, want.diags) {
				t.Fatalf("a repeated run (mode %d) reports\n%s\nthe first run reported\n%s\n%s",
					mode, strings.Join(again.diags, "\n"), strings.Join(want.diags, "\n"), where)
			}
			if again.miss != 0 || !again.offline {
				t.Fatalf("a repeated run (mode %d) is not served from the cache: offline=%t, misses=%d\n%s",
					mode, again.offline, again.miss, where)
			}
			if d := diffTrees(again.gen, got.gen) + diffTrees(again.cache, want.cache); d != "" {
				t.Fatalf("a repeated run (mode %d) changes files:\n%s\n%s", mode, d, where)
			}
			out.offlineChecks++
		}
	}
	return out
}

// splitLeftovers takes the SQLETCH323 of files below gen, which must have
// the given severity, out of a run's diagnostics and returns these files
// relative to gen, sorted.
func splitLeftovers(t *testing.T, diags []string, severity diagnostics.Severity) (files, rest []string) {
	t.Helper()
	prefix := fmt.Sprintf("%s|%d|<dir>/gen/", diagnostics.CodeGeneratedStale, severity)
	for _, d := range diags {
		if after, ok := strings.CutPrefix(d, prefix); ok && strings.Contains(d, "no target of a sqletch config") {
			file, _, _ := strings.Cut(after, ":")
			files = append(files, file)
			continue
		}
		rest = append(rest, d)
	}
	slices.Sort(files)
	return files, rest
}

func warmColdCorpus(n int) [][]byte {
	out := make([][]byte, 0, n)
	state := uint64(0xA24BAED4963EE407)
	for range n {
		b := make([]byte, 16)
		for i := range b {
			state = state*6364136223846793005 + 1442695040888963407
			b[i] = byte(state >> 56)
		}
		out = append(out, b)
	}
	return out
}

// fixedWarmCold are trajectories named by what they are about; each is
// the bytes decodeWarmCold reads. states is the project after the start
// and after every edit, and refused says which of them a run refuses:
// TestWarmCold_FixedTrajectories checks that the bytes still decode to
// exactly that, so a seed cannot come to mean another trajectory.
var fixedWarmCold = []struct {
	name    string
	data    []byte
	edits   []string
	states  []string
	refused []bool
}{
	// The tenant policy is declared and removed again: the last state is
	// the first one.
	{"a policy is added, then removed", []byte{0, 0, 1, 0, 1, 1, 0, 2, 0, 1, 0, 1, 1, 9},
		[]string{"policies", "policies"},
		[]string{
			"schema 0, policies 0, queries [1 0 1 1 0 2 0 1 0]",
			"schema 0, policies 1, queries [1 0 1 1 0 2 0 1 0]",
			"schema 0, policies 0, queries [1 0 1 1 0 2 0 1 0]",
		}, []bool{false, false, false}},
	{"a column becomes nullable", []byte{0, 1, 1, 1, 1, 1, 0, 2, 1, 1, 0, 0, 0},
		[]string{"schema"},
		[]string{
			"schema 0, policies 1, queries [1 1 1 1 0 2 1 1 0]",
			"schema 1, policies 1, queries [1 1 1 1 0 2 1 1 0]",
		}, []bool{false, false}},
	// users.note goes; UserNote reads it in both of its texts, so the
	// project stays refused and keeps the files of its first state.
	{"a column a query reads is dropped, then the query is edited", []byte{0, 0, 1, 1, 0, 0, 0, 0, 0, 0, 0, 1, 4, 6},
		[]string{"schema", "query 1"},
		[]string{
			"schema 0, policies 0, queries [1 1 0 0 0 0 0 0 0]",
			"schema 2, policies 0, queries [1 1 0 0 0 0 0 0 0]",
			"schema 2, policies 0, queries [1 2 0 0 0 0 0 0 0]",
		}, []bool{false, true, true}},
	{"a query is removed and another one edited", []byte{1, 2, 1, 1, 1, 1, 0, 2, 0, 1, 0, 1, 2 | 3<<2 | 1<<6, 2},
		[]string{"query 1", "query 0"},
		[]string{
			"schema 1, policies 2, queries [1 1 1 1 0 2 0 1 0]",
			"schema 1, policies 2, queries [1 0 1 1 0 2 0 1 0]",
			"schema 1, policies 2, queries [2 0 1 1 0 2 0 1 0]",
		}, []bool{false, false, false}},
	// BigOrders reads big_orders, which exists from schema 3 on. Policy
	// set 1 designates orders only (the read of the view is refused), set
	// 3 designates the view too.
	{"a view is designated after the view appears", []byte{0, 1, 0, 0, 0, 0, 1, 2, 0, 0, 0, 2, 8, 5, 1},
		[]string{"schema", "policies", "policies"},
		[]string{
			"schema 0, policies 1, queries [0 0 0 0 1 2 0 0 0]",
			"schema 3, policies 1, queries [0 0 0 0 1 2 0 0 0]",
			"schema 3, policies 3, queries [0 0 0 0 1 2 0 0 0]",
			"schema 3, policies 0, queries [0 0 0 0 1 2 0 0 0]",
		}, []bool{true, true, false, false}},
	// AllOrders opts out of the policy "tenant", which policy set 0 does
	// not declare.
	{"a refused opt-out becomes valid when the policy is declared", []byte{0, 0, 1, 0, 0, 0, 0, 0, 1, 0, 0, 0, 1},
		[]string{"policies"},
		[]string{
			"schema 0, policies 0, queries [1 0 0 0 0 0 1 0 0]",
			"schema 0, policies 1, queries [1 0 0 0 0 0 1 0 0]",
		}, []bool{true, false}},
}

func TestWarmCold_FixedTrajectories(t *testing.T) {
	for i, c := range fixedWarmCold {
		t.Run(c.name, func(t *testing.T) {
			start, steps := decodeWarmCold(c.data)
			states, edits := []string{start.String()}, []string(nil)
			for _, s := range steps {
				edits = append(edits, s.what)
				states = append(states, s.to.String())
			}
			if !slices.Equal(states, c.states) || !slices.Equal(edits, c.edits) {
				t.Fatalf("decodes to\n%s\nwith edits %q, want\n%s\nwith %q",
					strings.Join(states, "\n"), edits, strings.Join(c.states, "\n"), c.edits)
			}
			o := checkWarmCold(t, c.data)
			if !slices.Equal(o.trace, c.refused) {
				t.Fatalf("the states are refused as %v, want %v", o.trace, c.refused)
			}
			if o.clean == 0 {
				t.Fatalf("no state of this trajectory is accepted, so no output was compared: %+v", o)
			}
			switch i {
			case 0:
				// Added and removed: the project is back where it started.
				if states[len(states)-1] != states[0] || states[1] == states[0] {
					t.Fatalf("the trajectory does not return to its first state: %q", states)
				}
			case 2:
				// An accepted state, then refused ones: there were
				// generated files to keep, and they were compared.
				if o.kept != 2 {
					t.Fatalf("%d refused states had generated files to keep, want 2", o.kept)
				}
			}
		})
	}
}

func TestWarmCold_GeneratorIsLive(t *testing.T) {
	n := 60
	if testing.Short() {
		n = 15
	}
	var total wcOutcome
	total.changed = map[string]int{}
	for _, data := range warmColdCorpus(n) {
		o := checkWarmCold(t, data)
		total.states += o.states
		total.clean += o.clean
		total.refused += o.refused
		total.recovered += o.recovered
		total.kept += o.kept
		total.emptied += o.emptied
		total.offlineChecks += o.offlineChecks
		for k, v := range o.changed {
			total.changed[k] += v
		}
	}
	t.Logf("trajectories %d: states %d (accepted %d, of which without a query %d; refused %d; accepted right after a refused one %d; refused with generated files to keep %d), repeated runs %d, edits %v",
		n, total.states, total.clean, total.emptied, total.refused, total.recovered, total.kept, total.offlineChecks, total.changed)
	for _, c := range []struct {
		name      string
		got, want int
	}{
		{"accepted states with a query", total.clean - total.emptied, n / 2},
		{"refused states", total.refused, n / 2},
		{"accepted right after a refused one", total.recovered, n / 15},
		{"refused with generated files to keep", total.kept, n / 15},
		{"schema edits", total.changed["schema"], n / 6},
		{"policy edits", total.changed["policies"], n / 6},
		{"query edits", total.changed["query"], n / 3},
	} {
		if c.got < c.want {
			t.Errorf("%s: %d, want at least %d", c.name, c.got, c.want)
		}
	}
}

// FuzzWarmCold_SQLite: a project edited step by step (schema, policies,
// one query at a time), generated after every step over what the earlier
// steps left, reports and writes what a fresh project with the same
// files does; and a repeated run is served from the cache, reports the
// same diagnostics in the same order, and changes no file.
func FuzzWarmCold_SQLite(f *testing.F) {
	for _, c := range fixedWarmCold {
		f.Add(c.data)
	}
	for _, data := range warmColdCorpus(4) {
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		checkWarmCold(t, data)
	})
}
