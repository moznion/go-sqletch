package dialect

// NameAfterAS follows a token stream and tells which identifiers stand
// directly after AS. Such a word is a name on every dialect, however it
// is spelled: PostgreSQL accepts each reserved word as an output label
// (`SELECT o.id AS where`), so a reader that looks for a clause keyword
// must not take it for one.
//
// AS itself is a name after a dot (`o.as`) and after another AS
// (`o.id AS as`); the word behind it is then no label.
//
// The body of a CTE opens with keywords in this place, `AS [NOT]
// MATERIALIZED (`; the reader of a WITH list does not ask.
type NameAfterAS struct {
	afterAS, afterDot bool
}

// Next consumes one token and reports whether it is a name because it
// follows AS. White space and comments leave the state as it is. Call
// Reset where the text is interrupted by a template construct.
func (n *NameAfterAS) Next(tok Token) bool {
	switch tok.Kind {
	case KindWhitespace, KindLineComment, KindBlockComment:
		return false
	}
	isName := n.afterAS && tok.Kind == KindIdent
	n.afterAS = tok.Kind == KindIdent && !isName && !n.afterDot && ASCIIUpper(tok.Text) == "AS"
	n.afterDot = tok.Kind == KindOther && tok.Text == "."
	return isName
}

// Reset forgets the previous token.
func (n *NameAfterAS) Reset() { *n = NameAfterAS{} }
