package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The cache folds a target path and a query name to a small alphabet when
// it names an entry, and some filesystems ignore case. Whatever the
// spelling, generate keeps the entries it has just written, so the next
// run needs no database.
func TestGenerate_KeepsTheEntriesItWrote(t *testing.T) {
	for _, output := range []string{"gen/a.b", "gen v1", "génération", "./gen", "gen//sub/", "gen"} {
		t.Run(output, func(t *testing.T) {
			cfg := writeFanOutProject(t, `targets:
  - queries: ["app/signin/queries/q.sql"]
    output: {package: gen, path: "`+output+`"}
`)
			first := mustGenerate(t, cfg)
			if first.OracleMiss == 0 {
				t.Fatal("the first run filled nothing")
			}
			second := mustGenerate(t, cfg)
			if second.OracleMiss != 0 {
				t.Errorf("the second run had %d cache misses; tree: %v", second.OracleMiss, cacheTree(t, cfg))
			}
		})
	}
}

// A query renamed in case only keeps its directory on a case-insensitive
// filesystem: the entry is found under the old spelling.
func TestGenerate_KeepsEntriesOfAQueryRenamedInCase(t *testing.T) {
	cfg := writeFanOutProject(t, `targets:
  - queries: ["app/signin/queries/q.sql"]
    output: {package: gen, path: gen}
`)
	mustGenerate(t, cfg)
	src := filepath.Join(cfg.Dir, "app", "signin", "queries", "q.sql")
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte(strings.Replace(string(b), "SearchUsers", "Searchusers", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGenerate(t, cfg)
	if res := mustGenerate(t, cfg); res.OracleMiss != 0 {
		t.Errorf("%d cache misses; tree: %v", res.OracleMiss, cacheTree(t, cfg))
	}
	n := 0
	for _, f := range cacheTree(t, cfg) {
		if strings.HasPrefix(f, "oracle/") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("want one entry, got %v", cacheTree(t, cfg))
	}
}
