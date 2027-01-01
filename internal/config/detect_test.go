package config

import (
	"strings"
	"testing"
)

func TestIsConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		want bool
	}{
		"config":                  {validYAML, true},
		"comment and document":    {"# c\n---\n" + validYAML, true},
		"indented":                {"  dialect: x\n  targets: []\n", true},
		"flow":                    {"{dialect: x, targets: []}", true},
		"quoted":                  {"\"dialect\": x\n'targets': []\n", true},
		"explicit key":            {"? dialect\n: x\n? targets\n: []\n", true},
		"syntax error":            {"dialect: x\ntargets: [\n", true},
		"too deep to parse":       {"dialect: x\ntargets: " + strings.Repeat("[", maxNestingDepth+1), true},
		"too many tabs":           {"dialect: x\ntargets: []\n#" + strings.Repeat("\t", maxConfigTabs+1), true},
		"too many tokens":         {"dialect: x\ntargets: []\nx:\n" + strings.Repeat("- a\n", maxStructuralTokens), true},
		"nested keys":             {"a:\n  dialect: x\n  targets: []\n", false},
		"one key":                 {"dialect: x\na: targets\n", false},
		"values":                  {"a: dialect\nb: targets\n", false},
		"a list":                  {"- dialect\n- targets\n", false},
		"nested, syntax error":    {"a:\n  dialect: x\n  targets: [\n", false},
		"second document":         {"a: x\nb: y\n---\ndialect: x\ntargets: []\n", false},
		"empty":                   {"", false},
		"larger than a config is": {validYAML + "#" + strings.Repeat("x", maxConfigBytes), false},
	} {
		got, err := IsConfig(strings.NewReader(tc.yaml))
		if err != nil || got != tc.want {
			t.Errorf("%s: %v, %v, want %v", name, got, err, tc.want)
		}
	}
}
