package sqlite

import "github.com/moznion/go-sqletch/internal/dialect"

// SystemRelation reports the engine's own tables
// (dialect.SystemRelations). SQLite lets nobody create a table or view
// whose name begins with "sqlite_", in any database of the connection. It
// also reads `pragma_<name>` as a pragma, with or without arguments, where
// main has no relation of that name. Those are listed, because a TEMP view
// can have any other name; pragma_foreign_key_check, pragma_integrity_check
// and pragma_quick_check are left out, because they report on the rows of
// tables.
func (Profile) SystemRelation(schema, name string) bool {
	name = dialect.ASCIILower(name)
	switch dialect.ASCIILower(schema) {
	case "", "main":
		switch name {
		case "pragma_analysis_limit", "pragma_application_id", "pragma_auto_vacuum",
			"pragma_automatic_index", "pragma_busy_timeout", "pragma_cache_size",
			"pragma_cache_spill", "pragma_cell_size_check", "pragma_checkpoint_fullfsync",
			"pragma_collation_list", "pragma_compile_options", "pragma_count_changes",
			"pragma_data_version", "pragma_database_list", "pragma_defer_foreign_keys",
			"pragma_empty_result_callbacks", "pragma_encoding", "pragma_foreign_key_list",
			"pragma_foreign_keys", "pragma_freelist_count", "pragma_full_column_names",
			"pragma_fullfsync", "pragma_function_list", "pragma_hard_heap_limit",
			"pragma_ignore_check_constraints", "pragma_index_info", "pragma_index_list",
			"pragma_index_xinfo", "pragma_journal_mode", "pragma_journal_size_limit",
			"pragma_legacy_alter_table", "pragma_locking_mode", "pragma_max_page_count",
			"pragma_module_list", "pragma_optimize", "pragma_page_count", "pragma_page_size",
			"pragma_pragma_list", "pragma_query_only", "pragma_read_uncommitted",
			"pragma_recursive_triggers", "pragma_reverse_unordered_selects",
			"pragma_schema_version", "pragma_secure_delete", "pragma_short_column_names",
			"pragma_soft_heap_limit", "pragma_synchronous", "pragma_table_info",
			"pragma_table_list", "pragma_table_xinfo", "pragma_temp_store", "pragma_threads",
			"pragma_trusted_schema", "pragma_user_version", "pragma_writable_schema":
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
