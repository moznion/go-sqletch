package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestIsConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		want bool
	}{
		"config":                            {validYAML, true},
		"comment and document":              {"# c\n---\n" + validYAML, true},
		"indented":                          {"  dialect: x\n  targets: []\n", true},
		"flow":                              {"{dialect: x, targets: []}", true},
		"quoted":                            {"\"dialect\": x\n'targets': []\n", true},
		"escaped key":                       {"\"di\\u0061lect\": x\n\"t\\x61rgets\": []\n", true},
		"backslash, no config":              {"a: \"\\n\"\n", false},
		"backslash and merge, syntax error": {"<<: {a: x}\nb: \"\\n\"\nc: [\n", false},
		"explicit key":                      {"? dialect\n: x\n? targets\n: []\n", true},
		"syntax error":                      {"dialect: x\ntargets: [\n", true},
		"indented, syntax error":            {"# c\n---\n\n  # c\n  dialect: x\n  targets: [\n]]\n", true},
		"first line misplaced":              {"  version: 1\ndialect: x\ntargets: [\n", true},
		"too deep to parse":                 {"dialect: x\ntargets: " + strings.Repeat("[", maxNestingDepth+1), true},
		"too many tabs":                     {"dialect: x\ntargets: []\n#" + strings.Repeat("\t", maxConfigTabs+1), true},
		"too many tokens":                   {"dialect: x\ntargets: []\nx:\n" + strings.Repeat("- a\n", maxStructuralTokens), true},
		"duplicate key":                     {"dialect: x\ndialect: y\ntargets: []\n", true},
		"merge key":                         {"<<: {dialect: x}\ntargets: []\n", true},
		"merged alias":                      {"x: &b\n  dialect: x\n<<: *b\ntargets: []\n", true},
		"anchored document":                 {"&a\ndialect: x\ntargets: []\n", true},
		"tagged document":                   {"!!map\ndialect: x\ntargets: []\n", true},
		"keys without a value":              {"dialect:\ntargets:\n", true},
		"merge key, syntax error":           {"<<: {dialect: x}\ntargets: [\n", true},
		"merge bomb":                        {"dialect: x\ntargets: []\n" + mergeBomb(12), true},
		"merged below the top":              {"a:\n  <<: {dialect: x}\n  targets: []\n", false},
		"nested keys":                       {"a:\n  dialect: x\n  targets: []\n", false},
		"one key":                           {"dialect: x\na: targets\n", false},
		"values":                            {"a: dialect\nb: targets\n", false},
		"a list":                            {"- dialect\n- targets\n", false},
		"nested, syntax error":              {"a:\n  dialect: x\n  targets: [\n", false},
		"nested in an indented document, syntax error": {"  a:\n    dialect: x\n    targets: [\n", false},
		"keys at two depths, syntax error":             {"  a:\n  dialect: x\nb:\n  c: [\ntargets: 1\n", false},
		"workflow, syntax error":                       {"on: push\njobs:\n  test:\n    strategy:\n      matrix:\n        dialect: [a, b]\n        targets: [c\n", false},
		"second document":                              {"a: x\nb: y\n---\ndialect: x\ntargets: []\n", false},
		"empty":                                        {"", false},
		"larger than a config is":                      {validYAML + "#" + strings.Repeat("x", maxConfigBytes), false},
	} {
		got, err := IsConfig(strings.NewReader(tc.yaml))
		if err != nil || got != tc.want {
			t.Errorf("%s: %v, %v, want %v", name, got, err, tc.want)
		}
	}
}

// mergeBomb returns a small document that a decoder takes hours to expand:
// unlike plain aliases, merged mappings are copied at every use.
func mergeBomb(levels int) string {
	var b strings.Builder
	b.WriteString("a0: &a0 {k: 1}\n")
	for i := 1; i <= levels; i++ {
		fmt.Fprintf(&b, "a%d: &a%d\n", i, i)
		for j := range 9 {
			fmt.Fprintf(&b, "  m%d: {<<: *a%d}\n", j, i-1)
		}
	}
	return b.String()
}
