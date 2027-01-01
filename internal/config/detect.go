package config

import (
	"bytes"
	"io"
	"regexp"

	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/lexer"
	"github.com/goccy/go-yaml/parser"
)

// IsConfig reports whether r holds a sqletch config, whatever its file is
// called: a YAML document whose top level has the keys `dialect` and
// `targets`. A document that cannot be parsed is judged by lines that start
// with these keys, so that a config with a syntax error is not taken for
// something else. One larger than a config may be is none: Load refuses it.
func IsConfig(r io.Reader) (bool, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxConfigBytes+1))
	if err != nil {
		return false, err
	}
	if len(raw) > maxConfigBytes || !bytes.Contains(raw, []byte("dialect")) || !bytes.Contains(raw, []byte("targets")) {
		return false, nil
	}
	asText := dialectLine.Match(raw) && targetsLine.Match(raw)
	// The bounds that Load puts before the parser, for the same reason.
	if bytes.Count(raw, []byte{'\t'}) > maxConfigTabs {
		return asText, nil
	}
	tokens := lexer.Tokenize(string(raw))
	if _, over := depthOverTokens(tokens); over || len(tokens) > maxStructuralTokens {
		return asText, nil
	}
	file, err := parser.ParseBytes(raw, 0)
	if err != nil {
		return asText, nil
	}
	for _, doc := range file.Docs {
		if top, ok := doc.Body.(*ast.MappingNode); ok {
			return hasKey(top, "dialect") && hasKey(top, "targets"), nil
		}
	}
	return false, nil
}

var (
	dialectLine = regexp.MustCompile(`(?m)^["']?dialect["']?[ \t]*:`)
	targetsLine = regexp.MustCompile(`(?m)^["']?targets["']?[ \t]*:`)
)

func hasKey(m *ast.MappingNode, name string) bool {
	for _, v := range m.Values {
		var key ast.Node = v.Key
		if explicit, ok := key.(*ast.MappingKeyNode); ok {
			key = explicit.Value
		}
		if s, ok := key.(*ast.StringNode); ok && s.Value == name {
			return true
		}
	}
	return false
}
