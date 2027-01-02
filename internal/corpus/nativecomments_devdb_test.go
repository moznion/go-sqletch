//go:build devdb

package corpus

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// TestNativeCatalogComments_MatchServer: which comments of a schema
// statement take effect is the server's decision, so the server judges
// each one. Every statement creates or keeps a table t whose catalog
// shows whether the content ran.
func TestNativeCatalogComments_MatchServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN"), AllowDestructive: true, ServerVersion: "8.4",
		// A schema makes the acquisition reset a shared database, whose
		// other tables would stand in the server's snapshot only.
		SchemaSQL: []string{"CREATE TABLE t (id INT)"},
	})
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		t.Fatal(err)
	}
	server := mysql.NewOracle(conn)
	for _, ddl := range []string{
		"CREATE TABLE t (id INT, v INT /*!80000 NOT NULL */)",
		"CREATE TABLE t (id INT, v INT /*!80400 NOT NULL */)",
		"CREATE TABLE t (id INT, v INT /*!90000 NOT NULL */)",
		"CREATE TABLE t (id INT, v INT /*!99999 NOT NULL */)",
		"CREATE TABLE t (id INT, v INT /*! NOT NULL */)",
		"CREATE TABLE t (id INT, v INT/*!NOT NULL*/)",
		"CREATE TABLE t (id INT, v INT /*!80000NOT NULL*/)",
		"CREATE TABLE t (id INT, v INT /*T! NOT NULL */)",
		"CREATE TABLE t (id INT, v INT /*T![clustered_index] NOT NULL */)",
		"CREATE TABLE t (id INT, v INT /*M! NOT NULL */)",
		"CREATE TABLE t (id INT, v INT /* /*! NOT NULL */)",
		"CREATE TABLE t (id INT, v INT /*!80000 NOT /* plain */ NULL */)",
		"CREATE TABLE t (id INT, v INT /*!80000 NOT /*T! x */ NULL */)",
		"CREATE TABLE t (id INT, v VARCHAR(99) DEFAULT '/*!90000 x */' -- /*!90000\n NOT NULL)",
		"CREATE TABLE t (id INT, v VARCHAR(9) /*!80000 DEFAULT '*/' */ NOT NULL)",
		"CREATE TABLE t (id INT, v INT NOT NULL CHECK (v < 1 /*!80000 +*/ 2))",
		"CREATE TABLE t (id INT, v INT /*!90000 DEFAULT ' */ NOT NULL /* ' */)",
		"CREATE TABLE t (id INT/*!90000 , w INT */, v INT/*!80000 , x INT NOT NULL*/)",
		"/*!50003 CREATE TABLE t (id INT, v INT NOT NULL) */",
		"CREATE TABLE t (id INT) /*!50100 ENGINE=InnoDB */ /*!90000 NOSUCH=1 */",
	} {
		t.Run(ddl, func(t *testing.T) {
			if _, err := conn.Execute("DROP TABLE IF EXISTS t"); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Execute(ddl); err != nil {
				t.Fatalf("the server refuses the statement: %v", err)
			}
			want, err := server.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			native, err := mysql.NewNativeOracle([]cache.SchemaFile{{Path: "s.sql", Content: []byte(ddl + ";\n")}}, "8.4")
			if err != nil {
				t.Fatal(err)
			}
			got, err := native.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want.SchemaFP, got.SchemaFP = "fp", "fp"
			wb, err1 := cache.EncodeCatalog(want)
			gb, err2 := cache.EncodeCatalog(got)
			if err1 != nil || err2 != nil {
				t.Fatal(err1, err2)
			}
			if !bytes.Equal(wb, gb) {
				t.Errorf("catalog differs from the server's:\n%s", firstDiff(wb, gb))
			}
		})
	}
}
