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
// with these keys or a merge key, so that a config with a syntax error is not
// taken for something else. One larger than a config may be is none: Load
// refuses it.
func IsConfig(r io.Reader) (bool, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxConfigBytes+1))
	if err != nil {
		return false, err
	}
	if len(raw) > maxConfigBytes || !bytes.Contains(raw, []byte("dialect")) || !bytes.Contains(raw, []byte("targets")) {
		return false, nil
	}
	merge := mergeLine.Match(raw) // can hold either key
	asText := (merge || dialectLine.Match(raw)) && (merge || targetsLine.Match(raw))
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

var (
	dialectLine = regexp.MustCompile(`(?m)^["']?dialect["']?[ \t]*:`)
	mergeLine   = regexp.MustCompile(`(?m)^<<[ \t]*:`)
	targetsLine = regexp.MustCompile(`(?m)^["']?targets["']?[ \t]*:`)
)
