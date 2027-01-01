package sqlite

import "github.com/moznion/go-sqletch/internal/dialect"

// SystemRelation reports the engine's own tables
// (dialect.SystemRelations). SQLite lets nobody create a table or view
// whose name begins with "sqlite_", in any database of the connection.
func (Profile) SystemRelation(schema, name string) bool {
	switch dialect.ASCIILower(schema) {
	case "", "main", "temp":
	default:
		return false
	}
	switch dialect.ASCIILower(name) {
	case "sqlite_master", "sqlite_schema", "sqlite_temp_master", "sqlite_temp_schema",
		"sqlite_sequence", "sqlite_stat1", "sqlite_stat2", "sqlite_stat3", "sqlite_stat4":
		return true
	}
	return false
}
