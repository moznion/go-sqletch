package sqlite

import (
	"slices"

	rsql "github.com/rqlite/sql"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// replacesOnConflict reports whether a UNIQUE or PRIMARY KEY constraint of
// a stored CREATE TABLE statement says ON CONFLICT REPLACE: the engine then
// deletes the row that a new one collides with, unless the statement states
// another resolution. known is false when the statement holds the clause and
// the parser cannot tell where. NOT NULL ON CONFLICT REPLACE puts the
// default in place of a NULL and deletes nothing.
func replacesOnConflict(createSQL string) (replaces, known bool) {
	if has, sure := hasConflictReplace(createSQL); !sure {
		return false, false
	} else if !has {
		return false, true // the clause has no other spelling
	}
	parsed, err := Frontend{}.Parse(createSQL)
	if err != nil {
		return false, false
	}
	t, ok := parsed.(*tree)
	if !ok || len(t.stmts) != 1 {
		return false, false
	}
	ct, ok := t.stmts[0].(*rsql.CreateTableStatement)
	if !ok {
		return false, false
	}
	constraints := slices.Clone(ct.Constraints)
	for _, c := range ct.Columns {
		constraints = append(constraints, c.Constraints...)
	}
	for _, c := range constraints {
		var clause *rsql.ConflictClause
		switch v := c.(type) {
		case *rsql.PrimaryKeyConstraint:
			clause = v.Conflict
		case *rsql.UniqueConstraint:
			clause = v.Conflict
		}
		if clause != nil && clause.Replace.IsValid() {
			return true, true
		}
	}
	return false, true
}

// hasConflictReplace looks for the words CONFLICT REPLACE. sure is false
// for a text that cannot be read, and for one with a symbol after CONFLICT
// that the lexer does not know: the engine may read it as white space.
func hasConflictReplace(sql string) (has, sure bool) {
	conflict := false
	src := []byte(sql)
	for pos := 0; ; {
		tok, err := Profile{}.NextToken(src, pos)
		if err != nil {
			return false, false
		}
		pos = tok.End
		switch tok.Kind {
		case dialect.KindEOF:
			return false, true
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			continue
		case dialect.KindOther:
			if conflict {
				return false, false
			}
		}
		word := ""
		if tok.Kind == dialect.KindIdent {
			word = dialect.ASCIIUpper(tok.Text)
		}
		if conflict && word == "REPLACE" {
			return true, true
		}
		conflict = word == "CONFLICT"
	}
}

// ConstraintsResolveConflicts implements dialect.ConstraintConflicts. An OR
// clause replaces what the constraints say, and so does ON CONFLICT DO
// NOTHING without a target. With a target, the clause covers that constraint
// alone.
func (t *tree) ConstraintsResolveConflicts() bool {
	switch s := t.first().(type) {
	case *rsql.InsertStatement:
		if s.InsertOr.IsValid() || s.Replace.IsValid() {
			return false
		}
		for _, u := range s.UpsertClauses {
			if u != nil && !u.Lparen.IsValid() && u.DoNothing.IsValid() {
				return false
			}
		}
		return true
	case *rsql.UpdateStatement:
		return !s.UpdateOr.IsValid()
	}
	return false
}
