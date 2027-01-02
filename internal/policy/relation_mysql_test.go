package policy

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-mysql-org/go-mysql/client"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/packet"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// modelServer answers the statements of the MySQL snapshot from a model's
// direct edges, in the form MySQL 8.4 answers them, over the real wire
// protocol. It knows nothing of the catalog. Whether a server answers so is
// judged by TestPolicyRelationCoverage_MySQL (devdb).
type modelServer struct {
	m relModel
}

func (s *modelServer) answer(query string) (*gomysql.Resultset, error) {
	rows := gomysql.BuildSimpleTextResultset
	m := s.m
	// Every list is ordered by the name's bytes, as the statements ask.
	byName := make([]int, len(m.rels))
	for i := range byName {
		byName[i] = i
	}
	slices.SortFunc(byName, func(a, b int) int { return relNameLess(m.relName(a), m.relName(b)) })

	var out [][]any
	switch {
	case query == "SELECT DATABASE()":
		return rows([]string{"DATABASE()"}, [][]any{{"public"}})
	case strings.Contains(query, "FROM information_schema.columns"):
		for _, i := range byName {
			for c, col := range m.columns(i) {
				view := 0
				if m.rels[i].view {
					view = 1
				}
				out = append(out, []any{m.rels[i].name, c + 1, col, "bigint", 0, 0, view, "", 0})
			}
		}
		return rows([]string{"table_name", "ordinal_position", "column_name", "column_type", "not_null", "has_default", "is_view", "collation", "auto_increment"}, out)
	case strings.Contains(query, "FROM information_schema.view_table_usage"):
		for _, i := range byName {
			for _, d := range m.usedBy(i) {
				out = append(out, []any{m.rels[i].name, "public", m.rels[d].name, 1})
			}
		}
		return rows([]string{"view_name", "table_schema", "table_name", "local"}, out)
	case strings.Contains(query, "FROM information_schema.views"):
		for _, i := range byName {
			if !m.rels[i].view {
				continue
			}
			arms := []string{}
			for _, d := range m.rels[i].reads {
				arms = append(arms, "select `public`.`"+m.rels[d].name+"`.`id` AS `id` from `public`.`"+m.rels[d].name+"`")
			}
			if len(arms) == 0 {
				arms = []string{"select -(1) AS `id`"}
			}
			out = append(out, []any{m.rels[i].name, strings.Join(arms, " union all "), "public"})
		}
		return rows([]string{"table_name", "view_definition", "DATABASE()"}, out)
	case query == "SELECT @@lower_case_table_names":
		return rows([]string{"@@lower_case_table_names"}, [][]any{{0}})
	case strings.Contains(query, "FROM information_schema.tables") && strings.Contains(query, "engine = 'MRG_MYISAM'"):
		for _, i := range byName {
			if m.rels[i].kind == relMerge {
				out = append(out, []any{m.rels[i].name})
			}
		}
		return rows([]string{"table_name"}, out)
	}
	for i, r := range m.rels {
		if query != "SHOW CREATE TABLE `"+r.name+"`" {
			continue
		}
		ddl := "CREATE TABLE `" + r.name + "` (\n  `" + strings.Join(m.columns(i), "` bigint DEFAULT NULL,\n  `") + "` bigint DEFAULT NULL\n" +
			") ENGINE=MRG_MyISAM DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci"
		if members := m.members(i); len(members) > 0 {
			ddl += " UNION=(" + strings.Join(members, ",") + ")"
		}
		return rows([]string{"Table", "Create Table"}, [][]any{{r.name, ddl}})
	}
	return nil, fmt.Errorf("the model server does not know the statement %q: add its answer here", query)
}

// members lists the tables that name i as their MERGE table, quoted.
func (m relModel) members(i int) []string {
	var out []string
	for _, r := range m.rels {
		if slices.Contains(r.parents, i) {
			out = append(out, "`"+r.name+"`")
		}
	}
	return out
}

// serve is the server's side of one connection: the greeting, whatever
// login the client sends, and text results for COM_QUERY.
// go-mysql's own server package would bring new module dependencies.
func (s *modelServer) serve(nc net.Conn) error {
	c := packet.NewConn(nc)
	send := func(payload ...byte) error { return c.WritePacket(append(make([]byte, 4), payload...)) }
	capability := gomysql.CLIENT_LONG_PASSWORD | gomysql.CLIENT_PROTOCOL_41 | gomysql.CLIENT_TRANSACTIONS |
		gomysql.CLIENT_SECURE_CONNECTION | gomysql.CLIENT_PLUGIN_AUTH
	salt := "01234567890123456789"
	greeting := []byte{10}
	greeting = append(greeting, "8.4.0\x00\x01\x00\x00\x00"+salt[:8]+"\x00"...)
	greeting = append(greeting, byte(capability), byte(capability>>8), gomysql.DEFAULT_COLLATION_ID, 2, 0,
		byte(capability>>16), byte(capability>>24), byte(len(salt)+1))
	greeting = append(greeting, strings.Repeat("\x00", 10)+salt[8:]+"\x00"+gomysql.AUTH_NATIVE_PASSWORD+"\x00"...)
	if err := send(greeting...); err != nil {
		return err
	}
	if _, err := c.ReadPacket(); err != nil {
		return err
	}
	ok, eof := []byte{0, 0, 0, 2, 0, 0, 0}, []byte{0xfe, 0, 0, 2, 0}
	if err := send(ok...); err != nil {
		return err
	}
	for {
		c.ResetSequence()
		req, err := c.ReadPacket()
		if err != nil {
			return err
		}
		if len(req) == 0 || req[0] != gomysql.COM_QUERY {
			return nil // COM_QUIT
		}
		set, err := s.answer(string(req[1:]))
		if err != nil {
			msg := "\xff\x51\x04#HY000" + err.Error() // 1105, ER_UNKNOWN_ERROR
			if err := send([]byte(msg)...); err != nil {
				return err
			}
			continue
		}
		packets := [][]byte{{byte(len(set.Fields))}}
		for _, f := range set.Fields {
			packets = append(packets, f.Dump())
		}
		packets = append(packets, eof)
		for _, row := range set.RowDatas {
			packets = append(packets, row)
		}
		for _, p := range append(packets, eof) {
			if err := send(p...); err != nil {
				return err
			}
		}
	}
}

// startModelServer connects a client to a modelServer, once per process.
var startModelServer = sync.OnceValues(func() (*client.Conn, *modelServer) {
	s := &modelServer{}
	srv, cli := net.Pipe()
	go func() {
		_ = s.serve(srv)
		_ = srv.Close()
	}()
	dial := func(context.Context, string, string) (net.Conn, error) { return cli, nil }
	conn, err := client.ConnectWithDialer(context.Background(), "tcp", "model:3306", "model", "", "", dial)
	if err != nil {
		panic(fmt.Sprintf("connect to the model server: %v", err))
	}
	return conn, s
})

// mysqlSnapshot is the catalog the MySQL snapshot takes of the model.
func mysqlSnapshot(t *testing.T, m relModel) *cache.Catalog {
	t.Helper()
	conn, h := startModelServer()
	h.m = m
	cat, err := mysql.NewOracle(conn).Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot of the model: %v\nmodel:\n%s", err, m)
	}
	// Only a server with a view it cannot read answers "unknown": the
	// model states it, so it is put in here, with what follows from it
	// for the views above.
	_, unknown := m.viewDeps()
	for i, r := range m.rels {
		for j := range cat.Tables {
			if unknown[i] && cat.Tables[j].Name == r.name {
				cat.Tables[j].ReadsUnknown = true
			}
		}
	}
	return cat
}
