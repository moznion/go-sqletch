package template

import (
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// Token boundaries of the composed SQL. Everything that reads a template
// (the rules, the policy weaver and its check) reads the tokens of the
// template text, while the engine reads the composed text. The two agree
// only where composing joins no two tokens into one.

// keepsBoundary reports whether left, one complete token, is still one
// when right follows it directly.
func (fs *fileScan) keepsBoundary(left, right string) bool {
	tok, err := fs.profile.NextToken([]byte(left+right), 0)
	return err == nil && tok.End == len(left)
}

// placeholderText is a placeholder as the composer writes it: the first
// one, since no boundary depends on the number.
func (fs *fileScan) placeholderText() string {
	if dialect.StyleOf(fs.profile) == dialect.PlaceholderDollar {
		return "$1"
	}
	return "?"
}

// checkParamBoundaries reports each `:name` whose placeholder would join
// the token before it. PostgreSQL's `$1` does behind a name (`AND:a` is
// composed as the name `AND$1`) and behind a `$`, where it opens a
// dollar quote and turns the text up to the next `$$` from SQL into a
// string or from a string into SQL. The token behind a `:name` cannot
// join: the name already took every identifier character.
func (fs *fileScan) checkParamBoundaries(q *QueryTemplate) {
	check := func(text string, off int) {
		src := []byte(text)
		prev := ""
		for pos := 0; ; {
			tok, err := fs.profile.NextToken(src, pos)
			if err != nil || tok.Kind == dialect.KindEOF {
				return
			}
			if tok.Kind == dialect.KindParamRef && prev != "" && !fs.keepsBoundary(prev, fs.placeholderText()) {
				fs.emit(diagnostics.Errorf(diagnostics.CodeConstructGrammar, fs.span(off+tok.Start, off+tok.End),
					"parameter %q directly follows %q; its placeholder %s would join that token, and the database would read other SQL than the template says",
					tok.Text, prev, fs.placeholderText()).
					WithHint("put a space before %s", tok.Text))
			}
			prev = tok.Text
			pos = tok.End
		}
	}
	for _, it := range q.Items {
		switch v := it.(type) {
		case *Skeleton:
			check(v.Text, v.Span.Start)
		case *IfPresent:
			check(v.Body, v.BodySpan.Start)
		case *Choose:
			for _, c := range v.Cases {
				check(c.Body, c.Span.Start)
			}
			if v.Default != nil {
				check(v.Default.Body, v.Default.Span.Start)
			}
		case *OrderBy:
			for _, k := range v.Keys {
				check(k.Body, k.Span.Start)
			}
			if v.Default != nil {
				check(v.Default.Body, v.Default.Span.Start)
			}
		case *FilterTree:
			for _, p := range v.Predicates {
				check(p.Body, p.Span.Start)
			}
		}
	}
}
