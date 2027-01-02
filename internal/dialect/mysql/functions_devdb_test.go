//go:build devdb

package mysql_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// The native oracle's table of built-in functions is the server's answer
// for every function name that the parser or the server's help knows.
// SQLETCH_UPDATE_FUNCTIONS=1 rewrites it.
func TestMySQLFunctionTableMatchesServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		SchemaSQL:        []string{mysql.NativeTestDDL},
	})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	defer cleanup()

	names := map[string]bool{}
	for name := range mysql.FunctionArity {
		names[name] = true // one the server no longer has must be noticed
	}
	// Functions of the server's help tables that the parser does not name.
	// The account of the test cannot read those tables.
	for _, name := range []string{"extractvalue", "format_pico_time", "gtid_subset", "gtid_subtract", "icu_version",
		"json_schema_validation_report", "json_value", "master_pos_wait", "ps_current_thread_id", "ps_thread_id",
		"roles_graphml", "source_pos_wait", "statement_digest", "statement_digest_text", "std", "stddev",
		"updatexml", "variance", "wait_for_executed_gtid_set"} {
		names[name] = true
	}
	dir, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/pingcap/tidb/pkg/parser").Output()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "ast", "functions.go"))
	if err != nil {
		t.Fatal(err)
	}
	constants := regexp.MustCompile(`(?m)^\s+\w+\s+= "([a-z][a-z0-9_]*)"$`).FindAllSubmatch(src, -1)
	if len(constants) < 300 {
		t.Fatalf("only %d function names found in the parser; the pattern no longer fits", len(constants))
	}
	for _, m := range constants {
		names[string(m[1])] = true
	}

	server := map[string]uint32{}
	other := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		mask := uint32(0)
		// The name in another spelling, with arguments that were taken.
		respelled := func(args string) (forms uint32) {
			if mask != 0 {
				return 0 // known from the first accepted number
			}
			for form, written := range map[uint32]string{mysql.QuotedName: "`" + name + "`", mysql.SpacedName: name + " "} {
				stmt, err := conn.Prepare("SELECT " + written + "(" + args + ")")
				if err == nil {
					_ = stmt.Close()
					forms |= form
					continue
				}
				myErr, ok := errors.AsType[*gomysql.MyError](err)
				if !ok {
					t.Fatalf("%s(%s): %v", written, args, err)
				}
				switch myErr.Code {
				case gomysql.ER_SP_DOES_NOT_EXIST, gomysql.ER_FUNC_INEXISTENT_NAME_COLLISION, gomysql.ER_PARSE_ERROR:
				default:
					forms |= form
					other[fmt.Sprintf("%s(%s): %v", written, args, myErr)] = true
				}
			}
			return forms
		}
		for n := range mysql.ProbedArity {
			// The grammar wants a number in `now(1)` and a string in
			// `json_value('{}', '$')`.
			for _, arg := range []string{"NULL", "1", "'$'"} {
				args := strings.TrimSuffix(strings.Repeat(arg+", ", n), ", ")
				stmt, err := conn.Prepare("SELECT " + name + "(" + args + ")")
				if err == nil {
					_ = stmt.Close()
					mask |= 1<<n | respelled(args)
					continue
				}
				myErr, ok := errors.AsType[*gomysql.MyError](err)
				if !ok {
					t.Fatalf("%s with %d arguments: %v", name, n, err)
				}
				switch myErr.Code {
				case gomysql.ER_SP_DOES_NOT_EXIST, gomysql.ER_WRONG_PARAMCOUNT_TO_NATIVE_FCT, gomysql.ER_PARSE_ERROR:
				default:
					// The name and the number passed; the value, or the
					// missing FROM clause, did not.
					mask |= 1<<n | respelled(args)
					other[fmt.Sprintf("%s(%s): %v", name, args, myErr)] = true
				}
			}
		}
		if mask != 0 {
			server[name] = mask
		}
		for form, call := range map[uint32]string{mysql.Windowed: "(%s) OVER ()", mysql.WindowedDistinct: "(DISTINCT %s) OVER ()",
			mysql.DistinctArgument: "(DISTINCT %s)"} {
			for _, args := range []string{"1", "1, 1"} {
				if mask != 0 {
					if stmt, err := conn.Prepare("SELECT " + name + fmt.Sprintf(call, args)); err == nil {
						_ = stmt.Close()
						server[name] |= form
					}
				}
			}
		}
		// A list that takes the last probed numbers is taken to go on.
		for n := mysql.ProbedArity; mask>>(mysql.ProbedArity-2)&3 != 0 && n < 300; n = n*2 + 1 {
			if limit, limited := mysql.MaxArguments[name]; limited && n > limit {
				break
			}
			for _, n := range []int{n, n + 1} {
				if mask&(1<<(mysql.ProbedArity-2+(n-mysql.ProbedArity)%2)) == 0 {
					continue
				}
				args := strings.TrimSuffix(strings.Repeat("NULL, ", n), ", ")
				stmt, err := conn.Prepare("SELECT " + name + "(" + args + ")")
				if err == nil {
					_ = stmt.Close()
				} else if myErr, ok := errors.AsType[*gomysql.MyError](err); !ok || myErr.Code == gomysql.ER_WRONG_PARAMCOUNT_TO_NATIVE_FCT || myErr.Code == gomysql.ER_PARSE_ERROR {
					t.Errorf("%s does not take %d arguments (%v); add its limit to maxArguments", name, n, err)
				}
			}
		}
	}
	for _, line := range slices.Sorted(maps.Keys(other)) {
		t.Log(line)
	}
	if len(server) < 300 {
		t.Fatalf("only %d functions found; the probe is broken", len(server))
	}
	if os.Getenv("SQLETCH_UPDATE_FUNCTIONS") == "1" {
		var b strings.Builder
		b.WriteString("// Code generated by TestMySQLFunctionTableMatchesServer (SQLETCH_UPDATE_FUNCTIONS=1); DO NOT EDIT.\n\n")
		b.WriteString("package mysql\n\n")
		b.WriteString("// functionArity holds the built-in functions of MySQL 8.4 that take a plain\n")
		b.WriteString("// argument list: bit n is set when the server prepares a call with n arguments,\n")
		b.WriteString("// and the bits quotedName and spacedName when it takes the name so written,\n")
		b.WriteString("// windowed, windowedDistinct and distinctArgument when it takes OVER and DISTINCT.\n")
		b.WriteString("var functionArity = map[string]uint32{\n")
		for _, name := range slices.Sorted(maps.Keys(server)) {
			fmt.Fprintf(&b, "\t%q: 0x%05x,\n", name, server[name])
		}
		b.WriteString("}\n")
		if err := os.WriteFile("functions_table.go", []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	for name := range names {
		if server[name] != mysql.FunctionArity[name] {
			t.Errorf("%s: the server takes %022b, the table says %022b; rerun with SQLETCH_UPDATE_FUNCTIONS=1", name, server[name], mysql.FunctionArity[name])
		}
	}
}
