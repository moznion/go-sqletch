package sqlite

import (
	"strings"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// SystemRelation reports the engine's own tables
// (dialect.SystemRelations). SQLite lets nobody create a table or view
// whose name begins with "sqlite_", in any database of the connection. It
// also reads `pragma_<name>` as a pragma, with or without arguments, where
// main has no relation of that name. Three pragmas report on the rows of
// tables (row ids, constraint violations) and are left out.
func (Profile) SystemRelation(schema, name string) bool {
	name = dialect.ASCIILower(name)
	switch dialect.ASCIILower(schema) {
	case "", "main":
		if strings.HasPrefix(name, "pragma_") {
			switch name {
			case "pragma_foreign_key_check", "pragma_integrity_check", "pragma_quick_check":
				return false
			}
			return true
		}
	case "temp":
	default:
		return false
	}
	switch name {
	case "sqlite_master", "sqlite_schema", "sqlite_temp_master", "sqlite_temp_schema",
		"sqlite_sequence", "sqlite_stat1", "sqlite_stat2", "sqlite_stat3", "sqlite_stat4":
		return true
	}
	return false
}
