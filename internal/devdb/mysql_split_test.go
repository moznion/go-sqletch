package devdb

import (
	"slices"
	"testing"
)

// A TiDB comment in the schema is a comment to the server: it neither
// splits a statement nor keeps the following ones together.
func TestSplitStatements_TiDBComment(t *testing.T) {
	got := splitStatements("CREATE TABLE a (id INT /*T![auto_rand] AUTO_RANDOM; ' */);\nCREATE TABLE b (id INT); /*T! x; */ DROP TABLE a;")
	want := []string{
		"CREATE TABLE a (id INT /*T![auto_rand] AUTO_RANDOM; ' */)",
		"CREATE TABLE b (id INT)",
		"/*T! x; */ DROP TABLE a",
	}
	if !slices.Equal(got, want) {
		t.Errorf("statements = %q, want %q", got, want)
	}
}
