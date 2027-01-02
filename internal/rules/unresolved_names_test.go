package rules

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// A name that R3 finds in no relation the reference certainly reads is
// SQLETCH115 when only an optional join can have it. What the engines do
// with the boundary cases is cli.TestReachableShapes_*.
func TestR3_NamesOnlyAnOptionalJoinCanHave(t *testing.T) {
	cols := func(names ...string) (out []cache.Column) {
		for _, n := range names {
			out = append(out, cache.Column{Name: n})
		}
		return out
	}
	cat := &cache.Catalog{Tables: []cache.Table{
		{Schema: "s", Name: "docs", Cols: cols("id", "org_id", "title")},
		{Schema: "s", Name: "articles", Cols: cols("aid", "title")},
		{Schema: "s", Name: "orgs", Cols: cols("oid", "oname")},
		{Schema: "s", Name: "tags", Cols: cols("tid", "label")},
		{Schema: "s", Name: "blocks", Cols: cols("bid", "owner")},
		{Schema: "s", Name: "plain", Cols: cols("id")},
		{Schema: "z", Name: "plain", Cols: cols("id", "oname")},
		{Schema: "s", Name: "notes", Cols: cols("id", "oname")},
		{Schema: "z", Name: "notes", Cols: cols("id", "oname")},
	}}
	all := []string{"postgres", "mysql", "sqlite"}
	pg, sq := all[:1], all[2:]
	where := func(cond string) string {
		return "SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN orgs AS o ON o.oid = :x\n@endif\nWHERE TRUE AND " + cond
	}
	twice := func(rel, cond string) string {
		return strings.Replace(where(cond), "FROM docs AS d", "FROM "+rel+" AS d", 1)
	}
	opt := func(join, head, tail string) string {
		return "SELECT " + head + " FROM docs AS d\n@if-present(x)\nJOIN " + join + " ON d.id = :x\n@endif\n" + tail
	}
	cte := func(body, head, tail string) string { return "WITH q AS (" + body + ") " + opt("q", head, tail) }
	for _, tt := range []struct {
		name              string
		dialects, refused []string
		src               string
	}{
		{"column of the optional table", all, all, where("EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname)")},
		{"in the select list", all, all, where("d.title IN (SELECT oname FROM tags AS t)")},
		{"no FROM clause", all, all, where("(SELECT oname) = 'a'")},
		{"two levels down", all, all, where("EXISTS (SELECT 1 FROM tags AS t WHERE EXISTS (SELECT 1 FROM blocks AS b WHERE b.owner = oname))")},
		{"in an ON", all, all, where("EXISTS (SELECT 1 FROM tags AS t JOIN blocks AS b ON b.owner = oname)")},
		{"in an operand of a UNION", all, all, where("d.id IN (SELECT t.tid FROM tags AS t UNION SELECT b.bid FROM blocks AS b WHERE b.owner = oname)")},
		{"in a derived table of the subquery", all, all, where("EXISTS (SELECT 1 FROM (SELECT b.bid FROM blocks AS b WHERE b.owner = oname) AS q)")},
		{"in an ORDER BY expression beside an alias", pg, pg, where("d.id = (SELECT t.tid AS oname FROM tags AS t ORDER BY oname || 'a' LIMIT 1)")},
		{"behind an alias that WHERE cannot read", []string{"postgres", "mysql"}, []string{"postgres", "mysql"}, where("EXISTS (SELECT t.tid AS oname FROM tags AS t WHERE t.label = oname)")},
		{"a comparison with IN", sq, sq, where("EXISTS (SELECT 1 FROM tags AS t WHERE oname IN blocks)")},
		{"row of the optional relation", pg, pg, where("EXISTS (SELECT 1 FROM tags AS t WHERE t.tid = (o).oid)")},
		{"LATERAL", pg, pg, "SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN orgs AS o ON o.oid = :x\n@endif\nCROSS JOIN LATERAL (SELECT oname) AS q"},

		{"the subquery's table has it", all, nil, where("EXISTS (SELECT 1 FROM orgs AS i WHERE oname = 'a')")},
		{"an outer subquery's table has it", all, nil, where("EXISTS (SELECT 1 FROM orgs AS i WHERE EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname))")},
		{"a derived table may have it", all, nil, where("EXISTS (SELECT 1 FROM (SELECT * FROM orgs) AS i WHERE oname = 'a')")},
		{"a CTE may have it", all, nil, "WITH tags AS (SELECT * FROM orgs) " + where("EXISTS (SELECT 1 FROM tags WHERE oname = 'a')")},
		{"a table the catalog does not hold", all, nil, where("EXISTS (SELECT 1 FROM elsewhere AS e WHERE oname = 'a')")},
		{"a column alias list", pg, nil, where("EXISTS (SELECT 1 FROM tags AS t (oname) WHERE oname = 1)")},
		{"a table function", pg, nil, where("EXISTS (SELECT 1 FROM unnest(ARRAY['a']) AS oname WHERE oname = 'a')")},
		{"a table function without an alias", pg, nil, where("EXISTS (SELECT 1 FROM f(1) WHERE oname = 'a')")},
		{"a join alias", pg, nil, where("EXISTS (SELECT 1 FROM (orgs AS a JOIN tags AS b ON TRUE) AS j WHERE oname = 'a')")},
		{"a table-valued function", sq, nil, where("EXISTS (SELECT 1 FROM json_each('[]') WHERE value = oname OR key = 1)")},
		{"another table of the statement has it", all, nil, where("EXISTS (SELECT 1 FROM tags AS t WHERE t.label = title)")},
		{"merged by USING", all[1:], nil, "SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN docs AS e USING (title)\n@endif\nWHERE EXISTS (SELECT 1 FROM tags AS t WHERE t.label = title)"},
		{"under the same guard", all, nil, "SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN orgs AS o ON o.oid = :x\n@endif\nWHERE TRUE\n@if-present(x)\nAND EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname AND t.tid = :x)\n@endif\n"},
		{"ORDER BY an alias", all, nil, where("d.id = (SELECT t.tid AS oname FROM tags AS t ORDER BY oname LIMIT 1)")},
		{"GROUP BY an alias", all, nil, where("d.id IN (SELECT t.tid AS oname FROM tags AS t GROUP BY oname)")},
		{"HAVING an alias", all[1:], nil, where("d.id IN (SELECT max(t.tid) AS oname FROM tags AS t GROUP BY t.label HAVING oname > 1)")},
		{"WHERE an alias", sq, nil, where("d.id IN (SELECT t.tid AS oname FROM tags AS t WHERE oname > 1)")},
		{"ON an alias", sq, nil, where("d.id IN (SELECT t.tid AS oname FROM tags AS t JOIN blocks AS b ON oname > 1)")},
		{"a derived table does not see the alias beside it", sq, sq, where("d.id IN (SELECT t.tid AS oname FROM tags AS t JOIN (SELECT b.bid FROM blocks AS b WHERE b.owner = oname) AS q)")},
		{"ORDER BY of a UNION", all, nil, where("d.id IN (SELECT a.oid AS oname FROM orgs AS a UNION SELECT t.tid FROM tags AS t ORDER BY oname)")},
		{"ORDER BY a name the server gives", pg, nil, where("d.id = (SELECT oname(t.tid) FROM tags AS t ORDER BY oname LIMIT 1)")},
		{"row of the subquery's own relation", pg, nil, where("EXISTS (SELECT 1 FROM tags AS o WHERE o IS NOT NULL)")},
		{"IN a table", sq, nil, where("EXISTS (SELECT 1 FROM tags AS t WHERE t.tid IN oname)")},
		{"an implicit column", all, []string{"postgres", "mysql"}, where("EXISTS (SELECT 1 FROM tags AS t WHERE oid = 1)")},
		{"a CTE body", all, nil, "WITH c AS (SELECT oname FROM docs) " + where("d.id IN (SELECT 1 FROM c)")},

		// A qualifier whose relation has no such column.
		{"qualified, not in the nearest relation", all, all[1:], where("EXISTS (SELECT 1 FROM tags AS o WHERE o.oname = 'a')")},
		{"qualified, in no catalog relation", all, sq, where("EXISTS (SELECT 1 FROM tags AS o WHERE o.gen = 1)")},
		{"qualified, the outer relation is a CTE without it", all, nil, "WITH q AS (SELECT 1 AS a) SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN q AS o ON d.id = :x\n@endif\nWHERE EXISTS (SELECT 1 FROM tags AS o WHERE o.gen = 1)"},
		{"an output alias in a named window", sq, sq, where("EXISTS (SELECT t.tid AS oname, row_number() OVER w FROM tags AS t WINDOW w AS (ORDER BY oname))")},
		{"an output alias in the PARTITION BY of a named window", sq, sq, where("EXISTS (SELECT t.tid AS oname, row_number() OVER w FROM tags AS t WINDOW w AS (PARTITION BY oname))")},
		{"an outer subquery's output alias in a named window", sq, nil, where("EXISTS (SELECT a.tid AS oname FROM tags AS a WHERE EXISTS (SELECT row_number() OVER w FROM tags AS t WINDOW w AS (ORDER BY oname)))")},
		{"ORDER BY an alias beside a named window", sq, nil, where("EXISTS (SELECT t.tid AS oname, row_number() OVER w FROM tags AS t WINDOW w AS (ORDER BY t.tid) ORDER BY oname)")},
		{"behind parentheses with an alias", sq, sq, where("EXISTS (SELECT 1 FROM (tags) AS t WHERE oname = 1)")},
		{"behind a join in parentheses with an alias", sq, sq, where("EXISTS (SELECT 1 FROM (tags AS a JOIN blocks AS b) AS t WHERE oname = 1)")},
		{"parentheses with an alias have it", sq, nil, where("EXISTS (SELECT 1 FROM (orgs) AS t WHERE oname = 1)")},
		{"a join in parentheses with an alias has it", sq, nil, where("EXISTS (SELECT 1 FROM (tags AS a JOIN orgs AS b) AS t WHERE oname = 1)")},
		{"a derived table in parentheses with an alias may have it", sq, nil, where("EXISTS (SELECT 1 FROM ((SELECT * FROM orgs) AS a) AS t WHERE oname = 1)")},
		{"a CTE in parentheses with an alias may have it", sq, nil, "WITH q AS (SELECT * FROM orgs) " + where("EXISTS (SELECT 1 FROM (q) AS t WHERE oname = 1)")},
		{"qualified, parentheses without it", sq, sq, where("EXISTS (SELECT 1 FROM (tags) AS o WHERE o.oname = 1)")},
		{"qualified, a join in parentheses without it", sq, sq, where("EXISTS (SELECT 1 FROM (tags AS a JOIN blocks AS b) AS o WHERE o.oname = 1)")},
		{"qualified, parentheses with it", sq, nil, where("EXISTS (SELECT 1 FROM (orgs) AS o WHERE o.oname = 1)")},
		{"qualified, a join in parentheses with it", sq, nil, where("EXISTS (SELECT 1 FROM (orgs AS b JOIN tags AS a) AS o WHERE o.oname = 1)")},
		{"qualified, an alias that outer parentheses replace", sq, sq, where("EXISTS (SELECT 1 FROM ((orgs) AS o) AS k WHERE o.oname = 1)")},
		{"qualified, an alias that outer parentheses hide", sq, sq, where("EXISTS (SELECT 1 FROM ((orgs JOIN tags) AS o JOIN blocks) AS k WHERE o.oname = 1)")},
		{"qualified, an alias in parentheses around a join", sq, nil, where("EXISTS (SELECT 1 FROM ((orgs) AS o JOIN tags) AS k WHERE o.oname = 1)")},
		{"qualified, in the nearest relation", all, nil, where("EXISTS (SELECT 1 FROM tags AS o WHERE o.label = 'a')")},
		{"qualified, the nearest relation may have it", all, nil, where("EXISTS (SELECT 1 FROM (SELECT * FROM tags) AS o WHERE o.oname = 'a')")},
		{"qualified, an implicit column", sq, nil, where("EXISTS (SELECT 1 FROM tags AS o WHERE o.rowid = 1)")},

		{"join alias", sq, sq, "SELECT j.oname FROM docs AS d\n@if-present(x)\nJOIN (orgs) AS j ON d.id = :x\n@endif\n"},
		{"star of a join alias", sq, sq, "SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN (orgs) AS j ON d.id = :x\n@endif\nWHERE EXISTS (SELECT j.*)"},
		{"two optional join aliases", sq, nil, "SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN (orgs) AS j ON j.oid = :x\n@endif\n@if-present(y)\nJOIN (orgs) AS k ON k.oid = :y\n@endif\n"},
		{"an optional join alias beside a required one", sq, sq, "SELECT d.id FROM docs AS d JOIN (tags) AS k ON TRUE\n@if-present(x)\nJOIN (orgs) AS j ON j.oid = :x\n@endif\nWHERE j.oid = 1 AND k.tid = 1"},
		{"join alias beside a table-valued function", sq, nil, "SELECT json_each.value AS v FROM docs AS d JOIN json_each(d.title)\n@if-present(x)\nJOIN (orgs) AS j ON d.id = :x\n@endif\n"},
		{"join alias beside a qualified table of a subquery", sq, nil, "SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN (orgs) AS j ON d.id = :x\n@endif\nWHERE EXISTS (SELECT 1 FROM main.tags WHERE main.tags.label = 'a')"},
		{"join alias of a subquery", sq, nil, "SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN (orgs) AS j ON d.id = :x\n@endif\nWHERE EXISTS (SELECT 1 FROM (tags) AS k WHERE k.label = 'a')"},
		{"GROUP BY beside an unnamed output", pg, pg, where("EXISTS (SELECT 1, count(*), t.tid + 1, max(t.tid)::text FROM tags AS t GROUP BY t.tid, oname)")},
		{"expression in a grouping set", pg, pg, where("EXISTS (SELECT t.label AS oname FROM tags AS t GROUP BY t.label, ROLLUP (oname || 'a'))")},
		{"GROUP BY a row that has an alias", pg, nil, where("EXISTS (SELECT t.label AS oname, t.tid FROM tags AS t GROUP BY (oname, t.tid))")},
		{"GROUP BY a function's name", pg, nil, where("EXISTS (SELECT oname(t.tid) FROM tags AS t GROUP BY oname)")},
		{"ORDER BY a name that a cast gives", pg, nil, where("d.id = (SELECT (t.tid + 1)::oname FROM tags AS t ORDER BY oname LIMIT 1)")},
		{"a CTE that hides a table with the name", all, all, "WITH docs AS (SELECT 1 AS id, 2 AS org_id) SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN articles AS a ON a.aid = :x\n@endif\nWHERE EXISTS (SELECT 1 FROM tags AS t WHERE t.label = title)"},
		// Relations that the catalog does not describe.
		{"DISTINCT ON an output alias", pg, nil, cte("SELECT * FROM orgs", "DISTINCT ON (n) d.id + 1 AS n", "")},
		{"ROLLUP over an output alias", pg, nil, cte("SELECT * FROM orgs", "d.id + 1 AS n", "GROUP BY ROLLUP (n)")},
		{"GROUP BY a row with an output alias", pg, nil, cte("SELECT * FROM orgs", "d.id + 1 AS n, d.title", "GROUP BY (n, d.title)")},
		{"ORDER BY a name the server gives an output", pg, nil, cte("SELECT * FROM orgs", "count(*)", "ORDER BY count")},
		{"a written table with the name of a CTE", []string{"postgres", "sqlite"}, nil, "WITH docs AS (SELECT 1 AS id), q AS (SELECT * FROM orgs) UPDATE docs AS d SET title = 'a' FROM tags AS t\n@if-present(x)\nJOIN q ON t.tid = :x\n@endif\nWHERE title = 'a'"},
		{"a deleted table with the name of a CTE", pg, nil, "WITH docs AS (SELECT 1 AS id), q AS (SELECT * FROM orgs) DELETE FROM docs AS d USING tags AS t\n@if-present(x)\nJOIN q ON t.tid = :x\n@endif\nWHERE title = 'a'"},
		{"a read table with the name of a CTE", all, all, "WITH docs AS (SELECT 1 AS id), q AS (SELECT * FROM orgs) SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN q ON d.id = :x\n@endif\nWHERE title = 'a'"},
		{"a column named new", pg, pg, cte("SELECT * FROM orgs", "d.id", "WHERE new = 1")},
		{"a column named old in the select list", pg, pg, cte("SELECT * FROM orgs", "old", "")},
		{"a column named new in a subquery", pg, pg, cte("SELECT * FROM orgs", "d.id", "WHERE EXISTS (SELECT 1 FROM tags AS t WHERE t.tid = new)")},
		{"a column named new in the WHERE of an UPDATE", pg, pg, "WITH q AS (SELECT * FROM orgs) UPDATE docs AS d SET title = 'a' FROM tags AS t\n@if-present(x)\nJOIN q ON t.tid = :x\n@endif\nWHERE new = 1 RETURNING d.id"},
		{"the new row in a subquery of RETURNING", pg, nil, "WITH q AS (SELECT * FROM orgs) UPDATE docs AS d SET title = 'a' FROM tags AS t\n@if-present(x)\nJOIN q ON t.tid = :x\n@endif\nWHERE TRUE RETURNING (SELECT to_jsonb(new))"},
		{"the old row in RETURNING of a DELETE", pg, nil, "WITH q AS (SELECT * FROM orgs) DELETE FROM docs AS d USING tags AS t\n@if-present(x)\nJOIN q ON t.tid = :x\n@endif\nWHERE TRUE RETURNING to_jsonb(old)"},
		{"the old row in RETURNING", pg, nil, "WITH q AS (SELECT * FROM orgs) UPDATE docs AS d SET title = 'a' FROM tags AS t\n@if-present(x)\nJOIN q ON t.tid = :x\n@endif\nWHERE TRUE RETURNING to_jsonb(old), new"},
		{"ORDER BY the name of a CASE", pg, nil, cte("SELECT * FROM orgs", "d.id", `WHERE d.id = (SELECT CASE WHEN TRUE THEN t.tid END FROM tags AS t ORDER BY "case" LIMIT 1)`)},
		{"WHERE beside an output alias of the statement", all[:2], all[:2], cte("SELECT * FROM orgs", "d.id AS oname", "WHERE oname = 'a'")},
		{"a subquery in WHERE beside an output alias of the statement", all[:2], all[:2], cte("SELECT * FROM orgs", "d.id AS oname", "WHERE EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname)")},
		{"GROUP BY an expression of an output alias", all[1:2], nil, cte("SELECT * FROM orgs", "d.id AS n", "GROUP BY n + 1")},
		{"a LATERAL body does not see its own output", all[:2], all[:2], cte("SELECT 1 AS score", "d.id", "CROSS JOIN LATERAL (SELECT score AS score) AS r")},
		{"a LATERAL body does not see a later item", all[:2], all[:2], cte("SELECT 1 AS score", "d.id", "CROSS JOIN LATERAL (SELECT score AS s) AS r JOIN (SELECT * FROM tags) AS l ON TRUE")},
		{"a LATERAL body does not see a later table", all[:2], all[:2], opt("orgs AS o", "d.id", "CROSS JOIN LATERAL (SELECT oname AS s) AS r JOIN orgs AS o2 ON TRUE")},
		{"a LATERAL body sees an item before it", all[:2], nil, cte("SELECT 1 AS score", "d.id", "JOIN (SELECT * FROM tags) AS l ON TRUE CROSS JOIN LATERAL (SELECT score AS s) AS r")},
		{"an ON does not see an item beside its join", all[:2], all[:2], cte("SELECT 1 AS score", "d.id", "JOIN tags AS t ON t.tid = score JOIN (SELECT * FROM tags) AS l ON TRUE")},
		{"a function does not see its own output", pg, pg, cte("SELECT 1 AS score", "d.id", "JOIN generate_series(1, score) AS g ON TRUE")},
		{"DISTINCT ON an alias that an optional CTE states", pg, nil, cte("SELECT 1 AS n", "DISTINCT ON (n) d.id + 1 AS n", "ORDER BY n")},
		{"DISTINCT ON an alias that an optional table has", pg, nil, opt("orgs AS o", "DISTINCT ON (oname) d.id AS oname", "")},
		{"ORDER BY a given name that an optional CTE states", pg, nil, cte("SELECT 1 AS count", "count(*)", "ORDER BY count")},
		{"ORDER BY the type's name when the argument gives one", pg, pg, cte("SELECT 1 AS text", "d.id::text", "ORDER BY text")},
		{"GROUP BY a given name that an optional CTE states", pg, pg, cte("SELECT 1 AS lower", "lower(d.title)", "GROUP BY lower")},
		{"an unknown given name hides no stated one", pg, pg, cte("SELECT 1 AS score", "xmlelement(name a)", "ORDER BY score")},
		{"an ON in a later FROM item", pg, pg, "WITH q AS (SELECT 1 AS score) SELECT d.id FROM (SELECT * FROM tags) AS l, docs AS d\n@if-present(x)\nJOIN q ON d.id = :x\n@endif\nJOIN tags AS t ON t.tid = score\n"},
		{"a LATERAL body does not see the written table", pg, pg, "UPDATE orgs AS w SET oid = w.oid FROM docs AS d\n@if-present(x)\nJOIN orgs AS o ON o.oid = :x\n@endif\n, LATERAL (SELECT oname AS s) AS r WHERE w.oid = d.id"},
		{"a window beside an output alias", all[:2], all[:2], cte("SELECT 1 AS n", "d.id AS n, count(*) OVER w AS c", "GROUP BY d.id WINDOW w AS (PARTITION BY n)")},
		{"WHERE an output alias beside an optional CTE", sq, nil, "WITH q AS (SELECT * FROM orgs) SELECT d.id AS n FROM (SELECT 1 AS id) AS d\n@if-present(x)\nJOIN q ON d.id = :x\n@endif\nWHERE n = 1"},
		{"select list beside an output alias", sq, sq, "WITH q AS (SELECT * FROM orgs) SELECT d.id AS n, n + 1 AS m FROM (SELECT 1 AS id) AS d\n@if-present(x)\nJOIN q ON d.id = :x\n@endif\nWHERE d.id = 1"},
		{"ORDER BY the name of an expression", pg, nil, cte("SELECT * FROM orgs", "d.id + 1", "ORDER BY \"?column?\"")},
		{"ORDER BY the name of a scalar subquery", pg, nil, cte("SELECT 1 AS tid", "(SELECT t.tid FROM tags AS t LIMIT 1)", "ORDER BY tid")},
		{"an optional join alias spelled like its table", sq, sq, "SELECT d.id FROM docs AS d\n@if-present(x)\nJOIN (orgs) AS orgs ON orgs.oid = :x\n@endif\nWHERE orgs.oid = 1"},
		{"a name in two schemas, one with the column", all, all, twice("plain", "EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname)")},
		{"a stated schema without the column", all, all, twice("s.plain", "EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname)")},
		{"a stated schema with the column", all, nil, twice("z.plain", "EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname)")},
		{"a name in two schemas, both with the column", all, nil, twice("notes", "EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname)")},
		{"a name in two schemas beside a required table with the column", all, nil, strings.Replace(twice("plain", "EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname)"), "WHERE TRUE", "JOIN notes AS n ON TRUE WHERE TRUE", 1)},
		{"a name in two schemas beside an optional table without the column", all, nil, strings.Replace(twice("plain", "EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname)"), "JOIN orgs AS o ON o.oid", "JOIN tags AS o ON o.tid", 1)},
		{"a name in two schemas beside an optional CTE that states it", all, all, "WITH q AS (SELECT 1 AS oname) SELECT d.id FROM plain AS d\n@if-present(x)\nJOIN q ON d.id = :x\n@endif\nWHERE oname = 1"},
		{"a name in two schemas beside an optional CTE that states another", all, nil, "WITH q AS (SELECT 1 AS other) SELECT d.id FROM plain AS d\n@if-present(x)\nJOIN q ON d.id = :x\n@endif\nWHERE oname = 1"},
		{"a name in two schemas beside an optional CTE that may have it", all, nil, "WITH q AS (SELECT * FROM orgs) SELECT d.id FROM plain AS d\n@if-present(x)\nJOIN q ON d.id = :x\n@endif\nWHERE oname = 1"},
		{"a name in two schemas that the optional join merges", all[1:], nil, "SELECT d.id FROM plain AS d\n@if-present(x)\nJOIN orgs AS o USING (oname)\n@endif\nWHERE EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname)\n@if-present(x)\nAND d.id = :x\n@endif\n"},
		{"a name in two schemas that an optional NATURAL join merges", sq, nil, "SELECT d.id FROM plain AS d\n@if-present(x)\nNATURAL JOIN orgs AS o\n@endif\nWHERE EXISTS (SELECT 1 FROM tags AS t WHERE t.label = oname)\n@if-present(x)\nAND d.id = :x\n@endif\n"},
		{"WHERE beside an output alias", pg, pg, cte("SELECT * FROM orgs", "d.id + 1 AS n", "WHERE n = 1")},
		{"a stated name of an optional CTE", all, all, cte("SELECT 1 AS score", "score", "")},
		{"a stated name of an optional CTE, in a subquery", all, all, cte("SELECT 1 AS score", "d.id", "WHERE EXISTS (SELECT 1 FROM tags AS t WHERE t.tid = score)")},
		{"a stated name that is also a relation's", pg, pg, cte("SELECT 1 AS d", "d", "")},
		{"GROUP BY a stated name that is also an alias", all, all, cte("SELECT 1 AS score", "count(*) AS score", "GROUP BY score")},
		{"an unstated name of an optional CTE", all, all[:2], cte("SELECT * FROM orgs", "oname", "")},
		{"an optional table the catalog does not hold", all, all[:2], opt("elsewhere AS q", "score", "")},
		{"not the optional CTE's name", all, nil, "WITH q AS (SELECT 1 AS other) SELECT score FROM docs AS d JOIN (SELECT * FROM orgs) AS r ON TRUE\n@if-present(x)\nJOIN q ON d.id = :x\n@endif\n"},
		{"another unknown relation may have it", all, nil, "WITH q AS (SELECT 1 AS score) SELECT score FROM docs AS d JOIN (SELECT * FROM orgs) AS r ON TRUE\n@if-present(x)\nJOIN q ON d.id = :x\n@endif\n"},
		{"a table of the catalog has it", all, nil, cte("SELECT * FROM orgs", "title", "")},
		{"HAVING an output alias", all[1:], nil, cte("SELECT * FROM orgs", "d.id + 1 AS n", "GROUP BY d.id HAVING n > 1")},
		{"ORDER BY an output alias", all, nil, cte("SELECT * FROM orgs", "d.id + 1 AS n", "ORDER BY n")},
		{"GROUP BY an output alias", all, nil, cte("SELECT * FROM orgs", "d.id + 1 AS n", "GROUP BY n")},
		{"an implicit column of the statement", pg, nil, cte("SELECT * FROM orgs", "ctid", "")},
		{"IN a table, beside an unknown relation", sq, nil, cte("SELECT * FROM orgs", "d.id", "WHERE d.id IN tags")},
	} {
		for _, d := range tt.dialects {
			var profile dialect.LexerProfile = postgres.Profile{}
			var fe dialect.Frontend = postgres.Frontend{}
			switch d {
			case "mysql":
				profile, fe = mysql.Profile{}, mysql.Frontend{}
			case "sqlite":
				profile, fe = sqlite.Profile{}, sqlite.Frontend{}
			}
			t.Run(tt.name+"/"+d, func(t *testing.T) {
				src := "-- name: Q :many\n-- @param x: integer\n" + map[bool]string{true: "-- @param y: integer\n"}[strings.Contains(tt.src, ":y")] + tt.src + ";\n"
				diags := checkResolvedCat(t, profile, fe, cat, src)
				if slices.Contains(tt.refused, d) {
					if len(diags) == 0 || slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool { return d.Code != diagnostics.CodeScopeViolation }) {
						t.Errorf("want SQLETCH115, got %+v\n%s", diags, src)
					}
				} else if len(diags) != 0 {
					t.Errorf("unexpected %+v\n%s", diags, src)
				}
			})
		}
	}
}
