package template

import (
	"slices"
	"strings"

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

// composedTail is the end of a composed text: its last token that is no
// white space (a comment counts), and the white space behind it reduced
// to what can still matter: nothing, a blank or a newline (PostgreSQL
// joins an E'…' string with a quote on a later line).
type composedTail struct {
	tok  string
	kind dialect.TokenKind
	gap  string
}

// tailOf returns the end of text, or ok=false when it holds only white
// space; gap is then that white space.
func (fs *fileScan) tailOf(text string) (t composedTail, ok bool) {
	src := []byte(text)
	for pos := 0; ; {
		tok, err := fs.profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return t, ok
		}
		if tok.Kind == dialect.KindWhitespace {
			t.gap = joinGap(t.gap, tok.Text)
		} else {
			t, ok = composedTail{tok: tok.Text, kind: tok.Kind}, true
		}
		pos = tok.End
	}
}

// composedHead is the start of a composed text: the reduced white space
// in front and the first other token.
type composedHead struct {
	gap, first string
}

func (fs *fileScan) headOf(text string) composedHead {
	src := []byte(text)
	var h composedHead
	for pos := 0; ; {
		tok, err := fs.profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return h
		}
		if tok.Kind != dialect.KindWhitespace {
			h.first = tok.Text
			return h
		}
		h.gap = joinGap(h.gap, tok.Text)
		pos = tok.End
	}
}

// joinGap reduces two adjacent runs of white space. A run that holds a
// byte above ASCII stays as it is: SQLite's U+FEFF is white space where
// a token can start and a letter directly behind a name.
func joinGap(a, b string) string {
	s := a + b
	switch {
	case strings.ContainsFunc(s, func(r rune) bool { return r >= 0x80 }):
		return s
	case strings.ContainsAny(s, "\n\r"):
		return "\n"
	case s != "":
		return " "
	}
	return ""
}

// joins reports whether t and the text composed directly behind it are
// read as other tokens than each on its own. A number or a numbered
// placeholder ends before a letter to the profiles, but no engine reads
// `1AND` as two tokens, and PostgreSQL refuses `$1AND`.
func (fs *fileScan) joins(t composedTail, h composedHead) bool {
	if h.first == "" {
		return false
	}
	text := t.tok + joinGap(t.gap, h.gap) + h.first
	tok, err := fs.profile.NextToken([]byte(text), 0)
	if err != nil || tok.End != len(t.tok) {
		return true
	}
	numeric := t.kind == dialect.KindNumber || t.kind == dialect.KindPositionalParam && t.tok != "?"
	return numeric && fs.continuesWord(text[len(t.tok)])
}

// continuesWord reports a byte that the engine reads as part of the word
// before it. PostgreSQL's numbers end before a `$`.
func (fs *fileScan) continuesWord(c byte) bool {
	if c == '$' {
		return dialect.StyleOf(fs.profile) != dialect.PlaceholderDollar
	}
	return c == '_' || c >= 0x80 || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// composedTexts returns the texts that an item can contribute to a
// composed statement, as the renderer and runtime.Compose write them,
// with a placeholder for every parameter. Only the start and the end of
// each are exact: a list of sort keys is given by each key on its own.
func (fs *fileScan) composedTexts(it Item) []string {
	switch v := it.(type) {
	case *Skeleton:
		return []string{fs.withPlaceholders(v.Text)}
	case *IfPresent:
		body := fs.withPlaceholders(v.Body)
		switch v.Sep {
		case SepAnd:
			body = "AND (" + body + ")"
		case SepComma:
			body = ", " + body
		}
		return []string{"", "\n" + body}
	case *Choose:
		var out []string
		for _, c := range v.Cases {
			out = append(out, "\n"+fs.withPlaceholders(c.Body))
		}
		if v.Default != nil {
			out = append(out, "\n"+fs.withPlaceholders(v.Default.Body))
		}
		return out
	case *OrderBy:
		out := []string{"\n"}
		if v.Default != nil {
			out[0] += fs.withPlaceholders(v.Default.Body)
		}
		for _, k := range v.Keys {
			asc := "\nORDER BY " + fs.withPlaceholders(k.Body)
			out = append(out, asc, asc+" DESC")
		}
		return out
	case *InExpr:
		if dialect.StyleOf(fs.profile) == dialect.PlaceholderDollar {
			return []string{"= ANY(" + fs.placeholderText() + ")"}
		}
		return []string{"IN (" + fs.placeholderText() + ")", dialect.InEmptyOf(fs.profile)}
	case *FilterTree:
		return []string{"(TRUE)", "TRUE"}
	}
	return nil
}

// withPlaceholders returns text with its parameters replaced.
func (fs *fileScan) withPlaceholders(text string) string {
	src := []byte(text)
	var out strings.Builder
	copied := 0
	for pos := 0; ; {
		tok, err := fs.profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			out.Write(src[copied:])
			return out.String()
		}
		if tok.Kind == dialect.KindParamRef {
			out.Write(src[copied:tok.Start])
			out.WriteString(fs.placeholderText())
			copied = tok.End
		}
		pos = tok.End
	}
}

// checkConstructBoundaries reports each construct around which two
// tokens would join in some composed shape. An inactive fragment emits
// nothing, so the text before it and the text after it touch
// (`r@if-present(q) … @endifAND` is composed as `rAND`), and a body is
// trimmed, so the text after the end marker touches it. Such a shape is
// SQL nobody verified: only some shapes are parsed by default, and no
// check reads the composed tokens.
func (fs *fileScan) checkConstructBoundaries(q *QueryTemplate) {
	var tails []composedTail // every way the text so far can end
	for i, it := range q.Items {
		at := it
		if _, ok := it.(*Skeleton); ok && i > 0 {
			at = q.Items[i-1]
		}
		var next []composedTail
		add := func(t composedTail) {
			if !slices.Contains(next, t) {
				next = append(next, t)
			}
		}
		reported := false
		for _, text := range fs.composedTexts(it) {
			head := fs.headOf(text)
			for _, t := range tails {
				if !reported && fs.joins(t, head) {
					reported = true
					fs.emit(diagnostics.Errorf(diagnostics.CodeConstructGrammar, at.Raw(),
						"some shape of this query joins %q and %q around this construct: composed one behind the other, the database would read them as other tokens than the template has",
						t.tok, head.first).
						WithHint("put white space before the construct and after its end marker"))
				}
			}
			end, ok := fs.tailOf(text)
			if ok {
				add(end)
				continue
			}
			for _, t := range tails {
				t.gap = joinGap(t.gap, end.gap)
				add(t)
			}
		}
		tails = next
	}
}

// WordWouldJoin reports whether a keyword written directly behind the
// template text would join its last token.
func WordWouldJoin(profile dialect.LexerProfile, text string) bool {
	fs := &fileScan{profile: profile}
	t, ok := fs.tailOf(fs.withPlaceholders(text))
	return ok && fs.joins(t, composedHead{first: "WHERE"})
}
