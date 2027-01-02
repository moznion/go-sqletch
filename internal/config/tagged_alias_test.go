package config

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/token"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// taggedAliasBomb is aliasBomb with a tag in front of every collection. The
// decoder expands aliases below a tag like any other.
func taggedAliasBomb(tag string, levels, fan int) string {
	return strings.ReplaceAll(aliasBomb(levels, fan), " [*", " "+tag+" [*")
}

// A tag does not hide what it is put on from the expansion cap. Seven levels
// of nine are about 5 million nodes: over the cap, and still decoded within
// seconds and bounded memory where the guard does not see them.
func TestLoad_TaggedYAMLAliasBomb(t *testing.T) {
	for _, tag := range []string{"!!seq", "!custom"} {
		t.Run(tag, func(t *testing.T) {
			path := write(t, t.TempDir(), "sqletch.yaml", taggedAliasBomb(tag, 7, 9))
			done := make(chan []diagnostics.Diagnostic, 1)
			go func() {
				_, diags := Load(path)
				done <- diags
			}()
			select {
			case diags := <-done:
				if len(diags) != 1 || diags[0].Code != diagnostics.CodeConfigParse ||
					!strings.Contains(diags[0].Message, fmt.Sprint(maxExpandedNodes)) {
					t.Errorf("want the SQLETCH300 of the expansion cap, got %+v", diags)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("Load expanded the aliases")
			}
		})
	}
}

// Tags, anchors and aliases below the cap keep working, explicit keys,
// block scalars, directives and comments included.
func TestLoad_TaggedConfigLoads(t *testing.T) {
	cfg, diags := Load(write(t, t.TempDir(), "sqletch.yaml", "%YAML 1.2\n---\n# a comment\n"+
		validYAML+
		"static_expansion:\n  ? queries\n  : !!seq\n  - &q !!str GetUser\n  - *q\n  - |-\n    ListUsers\n"))
	if diagnostics.HasErrors(diags) {
		t.Fatalf("%+v", diags)
	}
	if got := strings.Join(cfg.Expansion.Queries, ","); got != "GetUser,GetUser,ListUsers" {
		t.Errorf("static_expansion.queries = %q", got)
	}
}

func TestExpandedNodeSize(t *testing.T) {
	type unknown struct{ ast.Node }
	big := map[string]int64{"big": 1000}
	alias := func() ast.Node {
		n := ast.Alias(nil)
		n.Value = ast.String(token.New("big", "big", nil))
		return n
	}
	tag := ast.Tag(nil)
	tag.Value = alias()
	key := ast.MappingKey(nil)
	key.Value = alias()
	entry := &ast.SequenceEntryNode{Value: alias()}
	for name, tc := range map[string]struct {
		n    ast.Node
		want int64
	}{
		"alias":     {alias(), 1000},
		"tag":       {tag, 1000},
		"key":       {key, 1000},
		"entry":     {entry, 1000},
		"empty tag": {ast.Tag(nil), 1},
		"scalar":    {ast.String(token.New("x", "x", nil)), 1},
		"unknown":   {unknown{}, maxExpandedNodes + 1},
	} {
		if got := expandedNodeSize(tc.n, big); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}
