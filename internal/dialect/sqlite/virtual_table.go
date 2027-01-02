package sqlite

import (
	"strings"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// virtualTable is what a CREATE VIRTUAL TABLE statement says about the
// relations its rows come from.
type virtualTable struct {
	reads        []string // names in the same database
	content      string   // FTS5 external content: the relation, or ""
	contentRowid string   // the column its rowid is matched with
}

// fts5Options are the options of FTS5 that name no relation.
var fts5Options = map[string]bool{
	"prefix": true, "tokenize": true, "columnsize": true, "detail": true, "locale": true,
	"contentless_delete": true, "contentless_unindexed": true, "tokendata": true,
}

// parseVirtualTable reads the stored statement of a virtual table. ok is
// false for a module, an option or a spelling it does not know: nothing
// then says what the table reads. FTS5 accepts the beginning of an option's
// name for the option (`c=notes` is `content=notes`), so a name that is not
// written out counts as unknown.
func parseVirtualTable(createSQL string) (vt virtualTable, ok bool) {
	module, args, ok := virtualTableArgs(createSQL)
	if !ok {
		return vt, false
	}
	switch module {
	case "fts5":
		return fts5Table(args)
	case "fts5vocab": // (table, type) or (database, table, type)
		names := make([]string, len(args))
		for i, a := range args {
			if len(a) != 1 {
				return vt, false
			}
			if names[i], ok = nameText(a[0]); !ok {
				return vt, false
			}
		}
		switch {
		case len(names) == 2:
			vt.reads = names[:1]
		case len(names) == 3 && dialect.ASCIILower(names[0]) == "main":
			vt.reads = names[1:2]
		default:
			return vt, false
		}
		return vt, true
	}
	return vt, false
}

func fts5Table(args [][]dialect.Token) (vt virtualTable, ok bool) {
	vt.contentRowid = "rowid"
	for _, a := range args {
		if len(a) < 2 || a[0].Kind != dialect.KindIdent || a[1].Text != "=" {
			for _, tok := range a {
				if tok.Kind == dialect.KindOperator {
					return virtualTable{}, false
				}
			}
			continue // a column
		}
		option := dialect.ASCIILower(a[0].Text)
		if fts5Options[option] {
			continue
		}
		if option != "content" && option != "content_rowid" || len(a) != 3 {
			return virtualTable{}, false
		}
		value, isName := nameText(a[2])
		if !isName {
			return virtualTable{}, false
		}
		if option == "content" {
			vt.content = value
		} else {
			vt.contentRowid = value
		}
	}
	if vt.content != "" {
		vt.reads = []string{vt.content}
	}
	return vt, true
}

// virtualTableArgs splits `CREATE VIRTUAL TABLE name USING module(a, b)`
// into the module, in lower case, and the tokens of each argument. A
// comment makes it fail: the module gets the text with the comment in it.
func virtualTableArgs(createSQL string) (module string, args [][]dialect.Token, ok bool) {
	var toks []dialect.Token
	src := []byte(createSQL)
	for pos := 0; ; {
		tok, err := Profile{}.NextToken(src, pos)
		if err != nil {
			return "", nil, false
		}
		if tok.Kind == dialect.KindEOF {
			break
		}
		pos = tok.End
		switch tok.Kind {
		case dialect.KindWhitespace:
			// FTS5 reads U+FEFF as a letter of the name beside it.
			if strings.Contains(tok.Text, byteOrderMark) {
				return "", nil, false
			}
		case dialect.KindLineComment, dialect.KindBlockComment:
			return "", nil, false
		default:
			toks = append(toks, tok)
		}
	}
	word := func(i int, w string) bool {
		return i < len(toks) && toks[i].Kind == dialect.KindIdent && dialect.ASCIIUpper(toks[i].Text) == w
	}
	// The engine stores the statement with a bare table name.
	if !word(0, "CREATE") || !word(1, "VIRTUAL") || !word(2, "TABLE") || !word(4, "USING") || len(toks) < 8 ||
		toks[6].Kind != dialect.KindLParen || toks[len(toks)-1].Kind != dialect.KindRParen {
		return "", nil, false
	}
	module, ok = nameText(toks[5])
	if !ok {
		return "", nil, false
	}
	args = [][]dialect.Token{nil}
	depth := 0
	for _, tok := range toks[7 : len(toks)-1] {
		switch tok.Kind {
		case dialect.KindLParen:
			depth++
		case dialect.KindRParen:
			if depth--; depth < 0 {
				return "", nil, false
			}
		case dialect.KindComma:
			if depth == 0 {
				args = append(args, nil)
				continue
			}
		}
		args[len(args)-1] = append(args[len(args)-1], tok)
	}
	return dialect.ASCIILower(module), args, depth == 0
}

// nameText is the name a token spells: an identifier, or one in any of
// SQLite's quotes.
func nameText(tok dialect.Token) (string, bool) {
	s := tok.Text
	switch tok.Kind {
	case dialect.KindIdent:
		return s, true
	case dialect.KindString, dialect.KindQuotedIdent:
		if len(s) < 2 {
			return "", false
		}
		switch q := s[:1]; q {
		case "'", `"`, "`":
			if !strings.HasSuffix(s, q) {
				return "", false
			}
			return strings.ReplaceAll(s[1:len(s)-1], q+q, q), true
		case "[":
			return s[1 : len(s)-1], s[len(s)-1] == ']'
		}
	}
	return "", false
}
