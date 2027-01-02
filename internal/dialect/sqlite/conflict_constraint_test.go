package sqlite

import "testing"

func TestReplacesOnConflict(t *testing.T) {
	for _, tc := range []struct {
		sql             string
		replaces, known bool
	}{
		{"CREATE TABLE t (a UNIQUE ON CONFLICT REPLACE)", true, true},
		{"CREATE TABLE t (a UNIQUE on conflict /* x */ replace)", true, true},
		{"CREATE TABLE t (a INTEGER PRIMARY KEY ON CONFLICT REPLACE)", true, true},
		{"CREATE TABLE t (a, b, PRIMARY KEY (a, b) ON CONFLICT REPLACE)", true, true},
		{"CREATE TABLE t (a, UNIQUE (a) ON CONFLICT REPLACE)", true, true},
		{"CREATE TABLE t (a UNIQUE ON CONFLICT IGNORE)", false, true},
		{"CREATE TABLE t (a NOT NULL ON CONFLICT REPLACE DEFAULT 1)", false, true},
		{"CREATE TABLE t (a UNIQUE, b DEFAULT 'ON CONFLICT REPLACE')", false, true},
		{"CREATE TABLE t (a UNIQUE)", false, true},
		// Not readable: refused only where the clause is there.
		{"CREATE VIRTUAL TABLE t USING fts5(a)", false, true},
		{"CREATE TABLE t (a UNIQUE ON CONFLICT REPLACE, %)", false, false},
		{"CREATE TABLE t (a 'open", false, false},
		// White space the engine reads between the words.
		{"CREATE TABLE t (a UNIQUE ON CONFLICT\fREPLACE)", true, true},
		{"CREATE TABLE t (a UNIQUE ON CONFLICT \vREPLACE)", true, true},
		{"CREATE TABLE t (a UNIQUE ON CONFLICT\ufeffREPLACE)", false, true}, // one name
		{"CREATE TABLE t (a UNIQUE ON CONFLICT \ufeffREPLACE)", true, true},
		{"CREATE TABLE t (a UNIQUE ON\fCONFLICT\f\ufeff\fREPLACE)", true, true},
		// A symbol inside the clause: nothing says what the engine reads.
		{"CREATE TABLE t (a UNIQUE ON CONFLICT \x01 REPLACE)", false, false},
		{"CREATE TABLE t (a UNIQUE ON CONFLICT \x01)", false, false},
		{"SELECT 1 AS conflict replace", false, false},
	} {
		if replaces, known := replacesOnConflict(tc.sql); replaces != tc.replaces || known != tc.known {
			t.Errorf("%s: replaces %v, known %v; want %v, %v", tc.sql, replaces, known, tc.replaces, tc.known)
		}
	}
}
