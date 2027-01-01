package config

import (
	"bytes"
	"io"
	"regexp"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/lexer"
)

// IsConfig reports whether r holds a sqletch config, whatever its file is
// called: a YAML document whose top level has the keys `dialect` and
// `targets`. A document that cannot be decoded is judged by lines that start
// with these keys or a merge key at the top level, so that a config with a
// syntax error is not taken for something else. One larger than a config may
// be is none: Load refuses it.
func IsConfig(r io.Reader) (bool, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxConfigBytes+1))
	if err != nil {
		return false, err
	}
	if len(raw) > maxConfigBytes {
		return false, nil
	}
	named := bytes.Contains(raw, []byte("dialect")) && bytes.Contains(raw, []byte("targets"))
	// A backslash can be an escape in a quoted key.
	if !named && !bytes.Contains(raw, []byte{'\\'}) {
		return false, nil
	}
	asText := named && hasKeyLines(raw)
	// The bounds that Load puts before the parser, for the same reason.
	if bytes.Count(raw, []byte{'\t'}) > maxConfigTabs {
		return asText, nil
	}
	tokens := lexer.Tokenize(string(raw))
	if _, over := depthOverTokens(tokens); over || len(tokens) > maxStructuralTokens {
		return asText, nil
	}
	// Merged mappings are copied at every use, so they can expand without end.
	if boundYAMLExpansion(raw) != nil {
		return asText, nil
	}
	// Load's decoder decides what the top-level keys are, so that a key
	// from a merge (`<<`) counts here as it does there.
	var top map[string]any
	if yaml.Unmarshal(raw, &top) != nil {
		return asText, nil
	}
	_, dialect := top["dialect"]
	_, targets := top["targets"]
	return dialect && targets, nil
}

// keyLine matches a line that starts with one of the keys, or with a merge
// key, which can hold either. Its groups are the indentation and the key.
var keyLine = regexp.MustCompile(`(?m)^( *)["']?(dialect|targets|<<)["']?[ \t]*:`)

// firstLine matches up to the first line with content. Its group is the
// indentation, which all top-level keys of the document share.
var firstLine = regexp.MustCompile(`\A(?:[ \t]*(?:#.*)?\r?\n|(?:---|%).*\n)*( *)`)

// hasKeyLines looks for lines with both keys at the top level: without
// indentation, or with that of the first line.
func hasKeyLines(raw []byte) bool {
	shared := len(firstLine.FindSubmatch(raw)[1])
	for _, indent := range []int{0, shared} {
		var dialect, targets bool
		for _, m := range keyLine.FindAllSubmatch(raw, -1) {
			if len(m[1]) == indent {
				key := string(m[2])
				dialect = dialect || key != "targets"
				targets = targets || key != "dialect"
			}
		}
		if dialect && targets {
			return true
		}
	}
	return false
}
