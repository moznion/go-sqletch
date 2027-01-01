package mysql

import (
	"errors"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/runtime"
)

// Under NO_BACKSLASH_ESCAPES the server ends the default at the second quote,
// so email is nullable and its NOT NULL is part of a comment. Read under the
// default mode, email is NOT NULL.
const modeDependentDDL = "CREATE TABLE users (id BIGINT PRIMARY KEY,\n" +
	"  path VARCHAR(99) DEFAULT '\\', email VARCHAR(255) NULL COMMENT ', email VARCHAR(255) NOT NULL -- '\n);"

func TestBuildCatalogSQLMode(t *testing.T) {
	for _, set := range []string{
		"SET sql_mode = ''",
		"SET sql_mode = 0",
		"SET SESSION sql_mode = 'STRICT_ALL_TABLES,no_zero_date'",
		"SET sql_mode = TRADITIONAL",
		"SET @@sql_mode = DEFAULT",
		"SET sql_mode = @@GLOBAL.sql_mode",
		"SET @OLD_SQL_MODE=@@SQL_MODE, SQL_MODE='NO_AUTO_VALUE_ON_ZERO'; SET SQL_MODE=@old_sql_mode",
		"SET @a = @@SESSION.sql_mode; SET sql_mode = ''; SET sql_mode = @a; SET @A = @@sql_mode; SET sql_mode = @a",
		"SET sql_mode = '' /*!90000 'NO_BACKSLASH_ESCAPES' */",
		"SET @a = @@sql_mode /*!90000 , @a = 'ANSI' */; SET sql_mode = @a",
		"/*!40101 SET @OLD_SQL_MODE=@@SQL_MODE */; /*!40101 SET SQL_MODE=IFNULL(@OLD_SQL_MODE, '') */",
		"SET @mode = 'ANSI'",
		"SET @sql_mode = 'ANSI'",
		"SET NAMES utf8mb4; SET FOREIGN_KEY_CHECKS = 0",
	} {
		if c := col(t, buildOne(t, set+";\n"+modeDependentDDL), "users", "email"); !c.NotNull {
			t.Errorf("%s: email is nullable", set)
		}
	}

	refused := []string{
		"SET sql_mode = 'ansi'",
		"SET sql_mode = ansi_quotes",
		"SET sql_mode = 'NO_ZERO_DATE,ANSI_QUOTES '",
		"SET GLOBAL sql_mode = 'ANSI'",
		"SET sql_mode = 4",
		"SET sql_mode = CONCAT(@@sql_mode, ',ANSI')",
		"SET sql_mode = 'ÁNSI'",
		"SET sql_mode = @unset",
		"SET sql_mode = IFNULL(@unset, '')",
		"SET sql_mode = IFNULL(@@sql_mode, 'ANSI')",
		"SET @a = 'ANSI'; SET sql_mode = @a",
		"SET @a = @@sql_mode; SET @A = 'ANSI'; SET sql_mode = @a",
		"SET @a = ''; SET sql_mode = @a",
		"SET @a = ''; SET @b = (@a := 'NO_BACKSLASH_ESCAPES'), sql_mode = @a",
		"SET @a = @@sql_mode; SET @b = (@a := 'ANSI'); SET sql_mode = @a",
		"SET @a = @@sql_mode; SET FOREIGN_KEY_CHECKS = (@a := 'ANSI'); SET sql_mode = @a",
		// The server skips a comment for a later version.
		"SET sql_mode='NO_BACKSLASH_ESCAPES' /*!90000 'X' */",
		"SET sql_mode='NO_BACKSLASH_ESCAPES' /*T! 'X' */",
		"SET sql_mode='NO_BACKSLASH' /*!80000 '_ESCAPES' */",
		"SET @a = @@sql_mode /*!80000 , @a = 'ANSI' */; SET sql_mode = @a",
		"/*!90000 SET @a = @@sql_mode */; SET sql_mode = @a",
		"SET @a = 'ANSI'; /*!90000 SET @a = '' */; SET sql_mode = @a",
		"SET @a = 'ANSI'; /*!90000 SET @a = @@sql_mode */; SET sql_mode = @a",
		// SET NAMES assigns no user variable.
		"SET @SetNAMES = 'ANSI'; SET NAMES utf8mb4; SET sql_mode = @SetNAMES",
		"SET @SetCharset = 'ANSI'; SET CHARACTER SET utf8mb4; SET sql_mode = @SetCharset",
		"SET sql_mode = @a; SET @a = 'ANSI'",
		"SET @a = @@sql_mode; SET @b = @a; SET sql_mode = @b",
		"SET @a = @@character_set_client; SET sql_mode = @a",
		"SET @a = @@sql_mode; SET sql_mode = IFNULL(@a, @b)",
		// The second assignment reads the variable of before the statement.
		"SET @a = 'ANSI'; SET @a = '', sql_mode = @a",
		"SET @a = ''; SET @b = (@a := 'ANSI'); SET sql_mode = @a",
		"SET @a = ''; SET sql_mode = (@a := 'ANSI')",
		"SET @a = @@sql_mode; SET @é = 'ANSI'; SET sql_mode = @a",
	}
	for _, mode := range runtime.MySQLParseModes() {
		refused = append(refused, "SET sql_mode = '"+mode+"'")
	}
	for _, set := range refused {
		// The mode holds for the files after it, too.
		_, err := BuildCatalog([]cache.SchemaFile{
			{Path: "a.sql", Content: []byte("CREATE TABLE t (a INT);\n" + set + ";")},
			{Path: "b.sql", Content: []byte(modeDependentDDL)},
		}, "8.4")
		ue, ok := errors.AsType[*UnsupportedDDLError](err)
		if !ok || !strings.Contains(ue.Msg, "sql_mode") || ue.File != "a.sql" || ue.Pos == 0 {
			t.Errorf("%s: error = %v, want a refusal of the SET", set, err)
		}
	}
}
