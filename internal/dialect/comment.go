package dialect

// CloseLineComment returns text with a newline appended when its last
// token is a line comment, and text itself otherwise. Without the
// newline, whatever is composed directly after the text (a closing
// parenthesis, a separator, more SQL) is read by the engine as part of
// the comment.
func CloseLineComment(profile LexerProfile, text string) string {
	src := []byte(text)
	last := KindEOF
	for pos := 0; pos < len(src); {
		tok, err := profile.NextToken(src, pos)
		if err != nil || tok.Kind == KindEOF || tok.End <= pos {
			break
		}
		last, pos = tok.Kind, tok.End
	}
	if last == KindLineComment {
		return text + "\n"
	}
	return text
}
