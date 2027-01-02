package mysql

import (
	"strings"
	"testing"
)

// The parser gives a parenthesized query with a WITH of its own the WITH in
// front of the parentheses, and the inner one is gone: no check would see
// what its CTEs read. MySQL runs these statements.
func TestParse_RefusesAWithClauseTheParserLoses(t *testing.T) {
	for _, sql := range []string{
		"WITH a AS (SELECT 1 AS id) (WITH users AS (SELECT id FROM orders) SELECT o.id FROM users AS o)",
		"WITH a AS (SELECT 1 AS id) ((WITH users AS (SELECT id FROM orders) SELECT o.id FROM users AS o))",
		"WITH a AS (SELECT 1 AS id) /* x */ (\n\twith recursive users (id) as (SELECT id FROM orders) SELECT o.id FROM users AS o)",
		"WITH a AS (SELECT 1 AS id) (WITH `users` AS (SELECT id FROM orders) SELECT o.id FROM users AS o)",
		"WITH a AS (SELECT 1 AS id) (WITH rollup AS (SELECT id FROM orders) SELECT o.id FROM rollup AS o)",
		"WITH a AS (SELECT 1 AS id) (WITH users AS (SELECT id FROM orders) SELECT o.id FROM users AS o UNION SELECT 1)",
		"SELECT d.id FROM (WITH a AS (SELECT 1 AS id) (WITH users AS (SELECT id FROM orders) SELECT o.id FROM users AS o)) AS d",
		"SELECT 1 WHERE 1 IN (WITH a AS (SELECT 1 AS id) (WITH users AS (SELECT id FROM orders) SELECT o.id FROM users AS o))",
		"WITH a AS (WITH b AS (SELECT 1 AS id) (WITH users AS (SELECT id FROM orders) SELECT o.id FROM users AS o)) SELECT a.id FROM a",
		"INSERT INTO t (id) WITH a AS (SELECT 1 AS id) (WITH users AS (SELECT id FROM orders) SELECT o.id FROM users AS o)",
	} {
		_, err := Frontend{}.Parse(sql)
		if err == nil || !strings.Contains(err.Error(), "WITH") {
			t.Errorf("accepted, or refused for another reason (%v):\n%s", err, sql)
		}
	}
}

// Every other place of the word, and every WITH that the tree keeps.
func TestParse_KeepsOtherWithClauses(t *testing.T) {
	for _, sql := range []string{
		"WITH a AS (SELECT 1 AS id), b AS (SELECT id FROM a) SELECT b.id FROM b",
		"WITH a AS (WITH b AS (SELECT 1 AS id) SELECT id FROM b) SELECT a.id FROM a",
		"(WITH a AS (SELECT 1 AS id) SELECT a.id FROM a)",
		"(WITH a AS (SELECT 1 AS id) SELECT a.id FROM a) UNION (WITH a AS (SELECT 2 AS id) SELECT a.id FROM a)",
		"WITH a AS (SELECT 1 AS id) (SELECT a.id FROM a) UNION (SELECT 2)",
		"WITH a AS (SELECT 1 AS id) (SELECT a.id FROM a) LIMIT 1",
		"WITH a AS (SELECT 1 AS id) SELECT d.id FROM (WITH b AS (SELECT id FROM a) SELECT id FROM b) AS d",
		"INSERT INTO t (id) WITH a AS (SELECT 1 AS id) SELECT a.id FROM a",
		"INSERT INTO t (id) (WITH a AS (SELECT 1 AS id) SELECT a.id FROM a)",
		"WITH a AS (SELECT 1 AS id) UPDATE t SET id = 2 WHERE id IN (WITH b AS (SELECT id FROM a) SELECT id FROM b)",
		"WITH a AS (SELECT 1 AS id) DELETE FROM t WHERE id IN (SELECT id FROM a)",
		"SELECT t.a, count(*) FROM t GROUP BY t.a WITH ROLLUP",
		"SELECT t.a, count(*) FROM t GROUP BY t.a WITH ROLLUP HAVING (t.a > 1)",
		"SELECT t.id FROM t WHERE MATCH (t.a) AGAINST ('x' WITH QUERY EXPANSION)",
		"SELECT t.`with`, t.with FROM t",
		"CREATE TABLE t (a TEXT, FULLTEXT KEY k (a) WITH PARSER ngram, KEY l (a(3)))",
		"CREATE VIEW v AS WITH a AS (SELECT 1 AS id) SELECT a.id FROM a",
		"CREATE VIEW v AS SELECT t.id FROM t WITH CHECK OPTION",
	} {
		if _, err := (Frontend{}).Parse(sql); err != nil {
			t.Errorf("%v\n%s", err, sql)
		}
	}
}
