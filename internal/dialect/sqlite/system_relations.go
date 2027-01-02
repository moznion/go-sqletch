package sqlite

import "github.com/moznion/go-sqletch/internal/dialect"

// SystemRelation reports the engine's own tables
// (dialect.SystemRelations). SQLite lets nobody create a table or view
// whose name begins with "sqlite_", in any database of the connection.
// Of the pragmas in function form (`pragma_table_info('t')`) it holds those
// that describe the schema or the engine. The others are left out:
// pragma_foreign_key_check returns the row ids of a table.
func (Profile) SystemRelation(schema, name string) bool {
	switch dialect.ASCIILower(schema) {
	case "", "main", "temp":
	default:
		return false
	}
	switch dialect.ASCIILower(name) {
	case "sqlite_master", "sqlite_schema", "sqlite_temp_master", "sqlite_temp_schema",
		"sqlite_sequence", "sqlite_stat1", "sqlite_stat2", "sqlite_stat3", "sqlite_stat4",
		"pragma_table_info", "pragma_table_xinfo", "pragma_table_list",
		"pragma_index_list", "pragma_index_info", "pragma_index_xinfo",
		"pragma_foreign_key_list", "pragma_database_list", "pragma_collation_list",
		"pragma_function_list", "pragma_module_list", "pragma_pragma_list", "pragma_compile_options":
		return true
	}
	return false
}
