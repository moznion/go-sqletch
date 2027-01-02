//go:build devdb

package e2e_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/codegen"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/nullability"
	"github.com/moznion/go-sqletch/internal/rules"
)

const getUserProfile = `-- name: GetUserProfile :one
SELECT u.id, u.email, u.nickname, u.org_id
FROM users AS u
WHERE u.id = :id
@if-present(status)
  AND u.status = :status
@endif
;
`

const findUserByEmail = `-- name: FindUserByEmail :maybe-one
SELECT u.id, u.email, u.nickname
FROM users AS u
WHERE u.email = :email;
`

// TestGeneratedModuleEndToEnd is the full-loop E2E: run the complete
// pipeline (scan → rules → renderings → oracle → nullability →
// codegen), materialize the generated package as a standalone Go
// module, compile it, and execute it against the dev database with
// NULL-heavy seed data. Scanning NULLs into the generated structs and
// shape selection through the public API are what's under test.
func TestGeneratedModuleEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_DSN"),
		AllowDestructive: true,
		ServerVersion:    "16",
		SchemaSQL:        []string{schemaSQL},
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer cleanup()

	conn, connCleanup, err := devdb.Acquire(ctx, devdb.Config{DSN: dsn, AllowDestructive: true})
	if err != nil {
		t.Fatal(err)
	}
	defer connCleanup()
	oracle := postgres.NewOracle(conn)
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Full pipeline for the corpus + the :one/:maybe-one nullable-
	// columns queries.
	var inputs []codegen.QueryInput
	for _, src := range []string{corpus["search_users"], corpus["list_audit_logs"], corpus["update_user_profile"], corpus["create_user"], corpus["signups_by_bucket"], corpus["coupled_choose"], corpus["when_and_having"], corpus["order_by_users"], corpus["filter_tree"], corpus["filter_tree_having"], corpus["in_list"], corpus["create_note"], corpus["set_note_tag"], getUserProfile, findUserByEmail} {
		q := compile(t, src)
		if d := rules.CheckLexical(postgres.Profile{}, q); len(d) != 0 {
			t.Fatalf("lexical: %+v", d)
		}
		rs, err := ast.Renderings(postgres.Profile{}, q)
		if err != nil {
			t.Fatal(err)
		}
		var descs []dialect.Desc
		for _, r := range rs {
			d, err := oracle.Describe(ctx, r.SQL)
			if err != nil {
				t.Fatalf("%s: describe: %v", q.Name, err)
			}
			descs = append(descs, d)
		}
		if d := rules.CheckTypeAgreement(q, rs, descs); len(d) != 0 {
			t.Fatalf("%s: agreement: %+v", q.Name, d)
		}
		types, d := rules.ResolveParamTypes(q, rs, descs)
		if len(d) != 0 {
			t.Fatalf("%s: types: %+v", q.Name, d)
		}
		typeMap := map[string]dialect.TypeRef{}
		for _, pt := range types {
			typeMap[pt.Name] = pt.Type
		}
		nullable, err := nullability.AnalyzeAll(postgres.Profile{}, postgres.Frontend{}, rs, descs, cat, nil)
		if err != nil {
			t.Fatal(err)
		}
		maxTree, err := postgres.Frontend{}.Parse(rs[0].SQL)
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, codegen.QueryInput{
			Q:          q,
			Frags:      codegen.BuildFrags(postgres.Profile{}, q),
			ParamTypes: typeMap,
			Columns:    descs[0].Columns,
			Nullable:   nullable,

			NullableParams: rules.DeriveNullableParams(postgres.Profile{}, q, rs[0], maxTree, cat),
		})
	}

	files, diags := codegen.Generate(codegen.Options{Package: "gen"}, postgres.TypeMap{}, inputs)
	if len(diags) != 0 {
		t.Fatalf("generate: %+v", diags)
	}

	// ---- materialize a standalone module --------------------------------
	dir := t.TempDir()
	genDir := filepath.Join(dir, "gen")
	if err := os.MkdirAll(genDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(genDir, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	parentMod, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	pgxVer := regexp.MustCompile(`github\.com/jackc/pgx/v5 (v[0-9A-Za-z.\-+]+)`).FindStringSubmatch(string(parentMod))
	if pgxVer == nil {
		t.Fatal("pgx version not found in parent go.mod")
	}
	optVer := regexp.MustCompile(`github\.com/moznion/go-optional (v[0-9A-Za-z.\-+]+)`).FindStringSubmatch(string(parentMod))
	if optVer == nil {
		t.Fatal("go-optional version not found in parent go.mod")
	}
	goMod := "module sqletchgen\n\ngo 1.24\n\nrequire (\n" +
		"\tgithub.com/jackc/pgx/v5 " + pgxVer[1] + "\n" +
		"\tgithub.com/moznion/go-optional " + optVer[1] + "\n" +
		"\tgithub.com/moznion/go-sqletch v0.0.0\n)\n\n" +
		"replace github.com/moznion/go-sqletch => " + repoRoot + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	parentSum, err := os.ReadFile(filepath.Join(repoRoot, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), parentSum, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(e2eMain), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) string {
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "SQLETCH_TEST_DSN="+dsn)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s failed: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	run("mod", "tidy")
	out := run("run", ".")
	if !strings.Contains(out, "E2E-OK") {
		t.Fatalf("generated module run did not report success:\n%s", out)
	}
}

const e2eMain = `package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-optional"

	"github.com/moznion/go-sqletch"
	sqletchruntime "github.com/moznion/go-sqletch/runtime"

	gen "sqletchgen/gen"
)

func die(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "FATAL:", err)
		os.Exit(1)
	}
}

func expect(cond bool, msg string) {
	if !cond {
		fmt.Fprintln(os.Stderr, "EXPECT FAILED:", msg)
		os.Exit(1)
	}
}

// obs records doc-18 observer events; the assertions at the end pin
// the 1:1 relationship this fixture has between cache accesses and
// executions, and the reject count of its deliberate misuses.
type obs struct {
	composeHits, composeMisses, execs, rejects int
	emptyKey                                   bool
}

func (o *obs) ObserveCompose(query string, key sqletchruntime.ShapeKey, hit bool) {
	if hit {
		o.composeHits++
	} else {
		o.composeMisses++
	}
}

func (o *obs) ObserveExec(_ context.Context, query, shapeKey string, _ time.Duration, _ int64, _ error) {
	o.execs++
	if shapeKey == "" {
		o.emptyKey = true
	}
}

func (o *obs) ObserveReject(_ context.Context, _ string, _ error) { o.rejects++ }

func main() {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("SQLETCH_TEST_DSN"))
	die(err)
	defer conn.Close(ctx)

	_, err = conn.Exec(ctx, ` + "`" + `
		TRUNCATE users, organization_users, audit_logs RESTART IDENTITY;
		INSERT INTO users (email, status, tenant_id, org_id, nickname) VALUES
			('alice@example.com', 'active', 1, 10, 'al'),
			('bob@example.com',   'active', 1, NULL, NULL),
			('carol@example.com', 'banned', 1, NULL, NULL);
		INSERT INTO organization_users (user_id, organization_id) VALUES (1, 77);
		INSERT INTO audit_logs (tenant_id, actor_id, action) VALUES
			(1, 1, 'login'), (1, NULL, 'cron'), (1, 2, 'logout');
	` + "`" + `)
	die(err)

	q := gen.New(conn)
	shapes := 0
	q.OnQuery(func(key, sql string) { shapes++ })
	ob := &obs{}
	q.SetObserver(ob)

	all, err := q.SearchUsers(ctx, gen.SearchUsersParams{Limit: 100})
	die(err)
	expect(len(all) == 3, "all users")

	active, err := q.SearchUsers(ctx, gen.SearchUsersParams{
		Status: sqletch.Present("active"),
		Sort:   gen.SearchUsersSortEmailAsc,
		Limit:  100,
	})
	die(err)
	expect(len(active) == 2 && active[0].Email == "alice@example.com", "active users sorted by email")

	org, err := q.SearchUsers(ctx, gen.SearchUsersParams{
		OrganizationID: sqletch.Present(int64(77)),
		Limit:          100,
	})
	die(err)
	expect(len(org) == 1 && org[0].ID == 1, "org-scoped join shape")

	// NULL-heavy scan through the generated :one function.
	bob, err := q.GetUserProfile(ctx, gen.GetUserProfileParams{ID: 2})
	die(err)
	expect(bob.Nickname.IsNone() && bob.OrgID.IsNone(), "bob's NULLs scan into None")
	alice, err := q.GetUserProfile(ctx, gen.GetUserProfileParams{ID: 1})
	die(err)
	expect(alice.Nickname.TakeOr("") == "al", "alice's nickname")

	_, err = q.GetUserProfile(ctx, gen.GetUserProfileParams{ID: 999})
	expect(errors.Is(err, pgx.ErrNoRows), "missing row yields pgx.ErrNoRows")

	// :maybe-one — no row is None, never an error; a hit is Some with
	// NULL columns still scanning into None fields.
	hitOpt, err := q.FindUserByEmail(ctx, gen.FindUserByEmailParams{Email: "bob@example.com"})
	die(err)
	hit, err := hitOpt.Take()
	die(err)
	expect(hit.ID == 2 && hit.Nickname.IsNone(), "maybe-one hit with NULL nickname")
	missOpt, err := q.FindUserByEmail(ctx, gen.FindUserByEmailParams{Email: "zoe@example.com"})
	die(err)
	expect(missOpt.IsNone(), "maybe-one miss is None, not an error")

	// PATCH semantics: update only the provided field; others untouched.
	upd, err := q.UpdateUserProfile(ctx, gen.UpdateUserProfileParams{
		ID:       1,
		Nickname: sqletch.Present(optional.Some("allie")),
	})
	die(err)
	expect(upd.Nickname.TakeOr("") == "allie", "nickname updated")
	expect(upd.Email == "alice@example.com", "email untouched by partial update")
	expect(upd.Bio.IsNone(), "bio untouched (still NULL)")

	upd2, err := q.UpdateUserProfile(ctx, gen.UpdateUserProfileParams{
		ID:       1,
		NewEmail: sqletch.Present("alice2@example.com"),
		Bio:      sqletch.Present(optional.Some("hello")),
	})
	die(err)
	expect(upd2.Email == "alice2@example.com", "email updated")
	expect(upd2.Nickname.TakeOr("") == "allie", "nickname survives the second patch")
	expect(upd2.Bio.TakeOr("") == "hello", "bio updated")

	// Minimal shape: no fields provided — the anchor keeps it valid.
	upd3, err := q.UpdateUserProfile(ctx, gen.UpdateUserProfileParams{ID: 1})
	die(err)
	expect(upd3.Email == "alice2@example.com", "no-op patch changes nothing")

	// Optional INSERT pairs: omitted columns receive their defaults
	// (NULL here); provided pairs land together.
	created, err := q.CreateUser(ctx, gen.CreateUserParams{
		Email:    "dave@example.com",
		Status:   "active",
		TenantID: 1,
	})
	die(err)
	expect(created.Nickname.IsNone() && created.Bio.IsNone(), "omitted optional columns default to NULL")
	created2, err := q.CreateUser(ctx, gen.CreateUserParams{
		Email:    "erin@example.com",
		Status:   "active",
		TenantID: 1,
		Nickname: sqletch.Present(optional.Some("er")),
	})
	die(err)
	expect(created2.Nickname.TakeOr("") == "er" && created2.Bio.IsNone(),
		"provided pair inserts, unprovided stays NULL")

	// Design 20: Present(None) clears a nullable column through a PATCH
	// instead of only leaving it untouched.
	upd4, err := q.UpdateUserProfile(ctx, gen.UpdateUserProfileParams{
		ID:  1,
		Bio: sqletch.Present(optional.None[string]()),
	})
	die(err)
	expect(upd4.Bio.IsNone(), "Present(None) clears bio to NULL")
	expect(upd4.Nickname.TakeOr("") == "allie", "omitted nickname untouched by the clearing patch")

	// Unguarded nullable value: None binds NULL. Guarded nullable pair:
	// omitted takes the non-NULL DEFAULT, Present(None) writes NULL.
	n1, err := q.CreateNote(ctx, gen.CreateNoteParams{UserID: 101})
	die(err)
	expect(n1.Tag.IsNone() && n1.Note.TakeOr("") == "n/a", "None tag is NULL; omitted note takes its DEFAULT")
	n2, err := q.CreateNote(ctx, gen.CreateNoteParams{UserID: 102, Tag: optional.Some("日本語"), Note: sqletch.Present(optional.None[string]())})
	die(err)
	expect(n2.Tag.TakeOr("") == "日本語" && n2.Note.IsNone(), "Some tag stored; Present(None) overrides the DEFAULT")
	n3, err := q.CreateNote(ctx, gen.CreateNoteParams{UserID: 103, Note: sqletch.Present(optional.Some("hi"))})
	die(err)
	expect(n3.Note.TakeOr("") == "hi" && n3.Tag.IsNone(), "Present(Some) note")

	// Cast-wrapped nullable UPDATE value (design 20 Q4).
	t1, err := q.SetNoteTag(ctx, gen.SetNoteTagParams{UserID: 102, Tag: optional.None[string]()})
	die(err)
	expect(t1.Tag.IsNone(), "cast-wrapped None clears the tag")
	t2, err := q.SetNoteTag(ctx, gen.SetNoteTagParams{UserID: 102, Tag: optional.Some("x")})
	die(err)
	expect(t2.Tag.TakeOr("") == "x", "cast-wrapped Some sets the tag")

	// @choose in a projection slot: the aggregation expression swaps
	// per case; a required enum's zero value errors before the DB.
	buckets, err := q.SignupsByBucket(ctx, gen.SignupsByBucketParams{
		Bucket: gen.SignupsByBucketBucketDaily,
		Since:  time.Now().Add(-24 * time.Hour),
	})
	die(err)
	total := int64(0)
	for _, b := range buckets {
		total += b.Signups
	}
	expect(total == 5, "daily buckets count all five users")
	_, err = q.SignupsByBucket(ctx, gen.SignupsByBucketParams{Since: time.Now()})
	expect(err != nil, "zero-value required @choose errors before touching the DB")

	// One @choose parameter drives the projection and the GROUP BY.
	oneGroup, err := q.UsersGrouped(ctx, gen.UsersGroupedParams{})
	die(err)
	expect(len(oneGroup) == 1 && oneGroup[0].Key.TakeOr("") == "all" && oneGroup[0].N == 5, "the @default of both blocks: one group")
	byStatus, err := q.UsersGrouped(ctx, gen.UsersGroupedParams{Grouping: gen.UsersGroupedGroupingStatus, Sort: gen.UsersGroupedSortN})
	die(err)
	grouped := int64(0)
	for _, g := range byStatus {
		expect(g.Key.TakeOr("") != "all", "the projection follows the GROUP BY case")
		grouped += g.N
	}
	expect(len(byStatus) > 1 && grouped == 5, "grouped by status")

	// @when value guard + HAVING conjunct: audit_logs has one row with
	// a NULL actor (the cron entry). include_cron=false filters it.
	act, err := q.TenantActivity(ctx, gen.TenantActivityParams{IncludeCron: true})
	die(err)
	expect(len(act) == 1 && act[0].Actions == 3, "all actions incl. cron")
	act, err = q.TenantActivity(ctx, gen.TenantActivityParams{IncludeCron: false})
	die(err)
	expect(len(act) == 1 && act[0].Actions == 2, "@when guard drops the NULL-actor row")
	act, err = q.TenantActivity(ctx, gen.TenantActivityParams{IncludeCron: true, MinActions: sqletch.Present(int64(99))})
	die(err)
	expect(len(act) == 0, "HAVING conjunct filters the group out")

	// @order-by: permutation + direction through the generated API.
	ord, err := q.OrderedUsers(ctx, gen.OrderedUsersParams{
		Sort:  []gen.OrderedUsersSortKey{gen.OrderedUsersSortEmailDesc, gen.OrderedUsersSortCreatedAtAsc},
		Limit: 100,
	})
	die(err)
	expect(len(ord) >= 5, "ordered users returned")
	expect(ord[0].Email > ord[len(ord)-1].Email, "email DESC is the primary key sequence")
	// The same selection as a typed key chain (design 27) sends the same
	// statement: the rows come back in the same order.
	chained, err := q.OrderedUsers(ctx, gen.OrderedUsersParams{
		Sort: gen.OrderedUsersSortByCreatedAt(
			gen.OrderedUsersSortByEmail(gen.NewOrderedUsersSortOrder(), sqletchruntime.Desc),
			sqletchruntime.Asc).Keys(),
		Limit: 100,
	})
	die(err)
	expect(len(chained) == len(ord), "key chain returns the same rows as the slice")
	for i := range chained {
		expect(chained[i].ID == ord[i].ID, "key chain orders rows like the slice")
	}
	// Empty selection falls back to @default (ORDER BY u.id ASC).
	ord, err = q.OrderedUsers(ctx, gen.OrderedUsersParams{Limit: 100})
	die(err)
	expect(ord[0].ID < ord[1].ID, "default sort by id")
	// Duplicate key selection errors before touching the DB.
	_, err = q.OrderedUsers(ctx, gen.OrderedUsersParams{
		Sort:  []gen.OrderedUsersSortKey{gen.OrderedUsersSortEmailAsc, gen.OrderedUsersSortEmailDesc},
		Limit: 1,
	})
	expect(err != nil, "duplicate order key rejected")

	// @filter-tree!: typed values cross the layer boundary, never SQL.
	// Required mode: the scope is an argument of a value type, so both
	// omitting it and passing nil fail to compile; the zero Tree is the
	// only way left to arrive without a decision, and it errors before
	// the DB. Unscoped is the explicit opt-out; And/Or compose the
	// closed vocabulary.
	_, err = q.FilterUsers(ctx, gen.FilterUsersScope{}, gen.FilterUsersParams{Limit: 100})
	expect(errors.Is(err, sqletchruntime.ErrFilterRequired), "zero tree rejected by @filter-tree!")

	unscoped, err := q.FilterUsers(ctx, gen.FilterUsersUnscoped(), gen.FilterUsersParams{Limit: 100})
	die(err)
	expect(len(unscoped) == 5, "Unscoped sees everyone")

	scoped, err := q.FilterUsers(ctx,
		gen.And(gen.FilterUsersTenant(1), gen.FilterUsersStatusEq("active")),
		gen.FilterUsersParams{Limit: 100})
	die(err)
	expect(len(scoped) == 4, "tenant AND active")

	either, err := q.FilterUsers(ctx,
		gen.Or(gen.FilterUsersStatusEq("banned"), gen.FilterUsersEmailPrefix("alice")),
		gen.FilterUsersParams{Limit: 100})
	die(err)
	expect(len(either) == 2, "banned OR alice*")

	// A combination without operands never removes the filter: an Or
	// is refused on a required and on an optional tree, at any depth,
	// and an And is the zero value. What is refused sends no SQL: the
	// OnQuery hook does not fire and no exec is observed.
	sentBefore, execsBefore := shapes, ob.execs
	var noLeaves []gen.FilterUsersScope // a list that is empty at run time
	_, err = q.FilterUsers(ctx, gen.Or(noLeaves...), gen.FilterUsersParams{Limit: 100})
	expect(errors.Is(err, sqletchruntime.ErrTreeEmptyOr), "empty Or refused by @filter-tree!")
	_, err = q.FilterUsers(ctx, gen.And(gen.FilterUsersTenant(1), gen.Or[gen.FilterUsersScope]()), gen.FilterUsersParams{Limit: 100})
	expect(errors.Is(err, sqletchruntime.ErrTreeEmptyOr), "empty Or refused below an And")
	_, err = q.FilterUsers(ctx, gen.And(noLeaves...), gen.FilterUsersParams{Limit: 100})
	expect(errors.Is(err, sqletchruntime.ErrFilterRequired), "empty And is the zero value for @filter-tree!")
	_, err = q.TenantVolumes(ctx, gen.TenantVolumesParams{Vol: gen.Or[gen.TenantVolumesVol]()})
	expect(errors.Is(err, sqletchruntime.ErrTreeEmptyOr), "empty Or refused by an optional @filter-tree")
	_, err = q.ExplainFilterUsers(ctx, gen.Or(noLeaves...), gen.FilterUsersParams{Limit: 100}, sqletchruntime.ExplainOptions{})
	expect(errors.Is(err, sqletchruntime.ErrTreeEmptyOr), "explain keeps the empty-Or rejection")
	expect(shapes == sentBefore && ob.execs == execsBefore, "a refused tree sends no SQL")

	// On an optional tree an empty And is the unset field: TRUE.
	allVolumes, err := q.TenantVolumes(ctx, gen.TenantVolumesParams{})
	die(err)
	emptyAnd, err := q.TenantVolumes(ctx, gen.TenantVolumesParams{Vol: gen.And[gen.TenantVolumesVol]()})
	die(err)
	expect(len(allVolumes) > 0 && len(emptyAnd) == len(allVolumes), "empty And renders TRUE on an optional @filter-tree")
	expect(shapes == sentBefore+2 && ob.execs == execsBefore+2, "the optional tree's two calls ran")

	// @in: a slice parameter crosses as one array bind (= ANY($n)).
	// Empty slice means "matches nothing", never "matches everything".
	inBoth, err := q.UsersInStatuses(ctx, gen.UsersInStatusesParams{
		TenantID: 1,
		Statuses: []string{"active", "banned"},
		Limit:    100,
	})
	die(err)
	expect(len(inBoth) == 5, "both statuses match every tenant-1 user")
	inBanned, err := q.UsersInStatuses(ctx, gen.UsersInStatusesParams{
		TenantID: 1,
		Statuses: []string{"banned"},
		Limit:    100,
	})
	die(err)
	expect(len(inBanned) == 1 && inBanned[0].Email == "carol@example.com", "single status")
	inNone, err := q.UsersInStatuses(ctx, gen.UsersInStatusesParams{
		TenantID: 1,
		Statuses: []string{},
		Limit:    100,
	})
	die(err)
	expect(len(inNone) == 0, "empty list matches nothing")
	inGuarded, err := q.UsersInStatuses(ctx, gen.UsersInStatusesParams{
		TenantID: 1,
		Statuses: []string{"active", "banned"},
		MinID:    sqletch.Present(int64(3)),
		Limit:    100,
	})
	die(err)
	expect(len(inGuarded) == 3 && inGuarded[0].ID == 3, "@in composes with a guarded conjunct")

	// Cursor pagination across two shapes.
	page1, err := q.ListAuditLogs(ctx, gen.ListAuditLogsParams{TenantID: 1, Limit: 2})
	die(err)
	expect(len(page1) == 2, "first page")
	page2, err := q.ListAuditLogs(ctx, gen.ListAuditLogsParams{
		TenantID: 1,
		AfterID:  sqletch.Present(page1[len(page1)-1].ID),
		Limit:    2,
	})
	die(err)
	expect(len(page2) == 1, "second page")
	expect(page1[1].ActorID.IsNone() || page2[0].ActorID.IsNone(), "NULL actor scans somewhere")

	expect(shapes >= 7, "OnQuery hook observed the calls")

	// Doc-17 observability: every cache access in this fixture is
	// followed by exactly one execution, the three deliberate misuses
	// (zero @choose, duplicate order key, zero tree) and the four
	// refused combinations are rejects that never reach the DB, and the scrape surface coheres.
	expect(ob.execs > 20 && ob.execs == ob.composeHits+ob.composeMisses,
		"one exec event per cache access")
	expect(ob.composeHits > 0, "repeated shapes hit the cache")
	expect(ob.rejects == 7, "the three deliberate misuses and the four refused combinations are rejects")
	expect(!ob.emptyKey, "exec events carry the canonical shape key")
	stats := q.Cache().Stats()
	expect(stats.Hits+stats.Misses == uint64(ob.composeHits+ob.composeMisses),
		"cache stats agree with observer events")
	expect(stats.Entries > 0 && stats.SQLBytes > 0, "resident entries accounted")
	top := q.Cache().TopShapes(5)
	expect(len(top) > 0 && top[0].Hits >= 1, "TopShapes ranks the repeated shape")
	expect(len(gen.ShapeSpace) >= 10, "ShapeSpace registry covers the fixture queries")
	expect(gen.ShapeSpace["SearchUsers"].Enumerable == 64 && gen.ShapeSpace["SearchUsers"].Exact,
		"SearchUsers enumerable count")
	expect(gen.ShapeSpace["FilterUsers"].Unbounded, "@filter-tree marks its query unbounded")

	// Design 22: Explain<Query>. Plan.SQL is byte-identical to what the
	// query method sends for the same arguments (seen through OnQuery).
	var lastSQL string
	q.OnQuery(func(_, sql string) { lastSQL = sql })
	searchArg := gen.SearchUsersParams{Status: sqletch.Present("active"), Sort: gen.SearchUsersSortEmailAsc, Limit: 10}
	_, err = q.SearchUsers(ctx, searchArg)
	die(err)
	lastSQL, executedSQL := "", lastSQL
	plan, err := q.ExplainSearchUsers(ctx, searchArg, sqletchruntime.ExplainOptions{})
	die(err)
	expect(lastSQL == "", "explain does not fire the OnQuery hook")
	expect(plan.SQL == executedSQL, "explained SQL is byte-identical to the executed SQL")
	expect(plan.Statement == "EXPLAIN "+plan.SQL, "text explain prefix")
	expect(plan.Query == "SearchUsers" && plan.ShapeKey != "" && !plan.Analyzed, "plan identifies query and shape")
	expect(strings.Contains(plan.Output, "Scan on users"), "text plan names the scan: "+plan.Output)
	jplan, err := q.ExplainSearchUsers(ctx, searchArg, sqletchruntime.ExplainOptions{Format: sqletchruntime.ExplainJSON})
	die(err)
	var jdoc []map[string]any
	expect(json.Unmarshal([]byte(jplan.Output), &jdoc) == nil && len(jdoc) == 1 && jdoc[0]["Plan"] != nil,
		"JSON plan parses: "+jplan.Output)
	_, err = q.ExplainSearchUsers(ctx, gen.SearchUsersParams{Limit: 1, Sort: gen.SearchUsersSort(99)}, sqletchruntime.ExplainOptions{})
	expect(err != nil, "explain keeps the @choose rejection")

	// @filter-tree!: the tree stays a required argument and its key
	// segment reaches Plan.ShapeKey; the zero tree is still refused.
	tplan, err := q.ExplainFilterUsers(ctx, gen.And(gen.FilterUsersTenant(1), gen.FilterUsersStatusEq("active")),
		gen.FilterUsersParams{Limit: 100}, sqletchruntime.ExplainOptions{})
	die(err)
	expect(strings.Contains(tplan.ShapeKey, ";t="), "tree shape key: "+tplan.ShapeKey)
	_, err = q.ExplainFilterUsers(ctx, gen.FilterUsersScope{}, gen.FilterUsersParams{Limit: 1}, sqletchruntime.ExplainOptions{})
	expect(errors.Is(err, sqletchruntime.ErrFilterRequired), "explain keeps the zero-tree rejection")

	// ANALYZE executes inside a rolled-back transaction: actual timings
	// in the plan, nothing written afterwards — UPDATE and INSERT alike.
	countUsers := func() int64 {
		var n int64
		die(conn.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&n))
		return n
	}
	before, err := q.GetUserProfile(ctx, gen.GetUserProfileParams{ID: 1})
	die(err)
	users := countUsers()
	aplan, err := q.ExplainUpdateUserProfile(ctx,
		gen.UpdateUserProfileParams{ID: 1, NewEmail: sqletch.Present("analyzed@example.com")},
		sqletchruntime.ExplainOptions{Analyze: true})
	die(err)
	expect(aplan.Analyzed && strings.Contains(aplan.Output, "actual time"), "analyze reports actuals: "+aplan.Output)
	expect(aplan.Statement == "EXPLAIN (ANALYZE) "+aplan.SQL, "analyze prefix")
	_, err = q.ExplainCreateUser(ctx, gen.CreateUserParams{Email: "ghost@example.com", Status: "active", TenantID: 1},
		sqletchruntime.ExplainOptions{Analyze: true, Format: sqletchruntime.ExplainJSON})
	die(err)
	after, err := q.GetUserProfile(ctx, gen.GetUserProfileParams{ID: 1})
	die(err)
	expect(after.Email == before.Email, "explain analyze rolled the UPDATE back")
	expect(countUsers() == users, "explain analyze rolled the INSERT back")

	// Inside a caller's transaction the ANALYZE scope is a savepoint:
	// rolled back on its own, the caller's tx stays usable and keeps
	// its own earlier write.
	tx, err := conn.Begin(ctx)
	die(err)
	qtx := q.WithTx(tx)
	_, err = qtx.UpdateUserProfile(ctx, gen.UpdateUserProfileParams{ID: 2, Nickname: sqletch.Present(optional.Some("in-tx"))})
	die(err)
	_, err = qtx.ExplainUpdateUserProfile(ctx,
		gen.UpdateUserProfileParams{ID: 2, Nickname: sqletch.Present(optional.Some("savepoint"))},
		sqletchruntime.ExplainOptions{Analyze: true})
	die(err)
	inTx, err := qtx.GetUserProfile(ctx, gen.GetUserProfileParams{ID: 2})
	die(err)
	expect(inTx.Nickname.TakeOr("") == "in-tx", "savepoint undid only the explained write")
	die(tx.Rollback(ctx))

	// A savepoint the caller holds survives the ANALYZE, whatever its
	// name. sp_1 is the name pgx's Tx.Begin would set and leave behind,
	// hiding the caller's savepoint of that name.
	tx, err = conn.Begin(ctx)
	die(err)
	qtx = q.WithTx(tx)
	nicknameIn := func() string {
		p, err := qtx.GetUserProfile(ctx, gen.GetUserProfileParams{ID: 2})
		die(err)
		return p.Nickname.TakeOr("<null>")
	}
	_, err = qtx.UpdateUserProfile(ctx, gen.UpdateUserProfileParams{ID: 2, Nickname: sqletch.Present(optional.Some("kept"))})
	die(err)
	for _, name := range []string{"sp_1", "sqletch_explain"} {
		_, err = tx.Exec(ctx, "SAVEPOINT "+name)
		die(err)
		_, err = qtx.UpdateUserProfile(ctx, gen.UpdateUserProfileParams{ID: 2, Nickname: sqletch.Present(optional.Some("after-savepoint"))})
		die(err)
		_, err = qtx.ExplainUpdateUserProfile(ctx,
			gen.UpdateUserProfileParams{ID: 2, Nickname: sqletch.Present(optional.Some("explained"))},
			sqletchruntime.ExplainOptions{Analyze: true})
		die(err)
		expect(nicknameIn() == "after-savepoint", name+": the explained write is gone, the caller's write stays")
		_, err = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+name)
		expect(err == nil, fmt.Sprintf("%s: the caller's savepoint still exists after ANALYZE: %v", name, err))
		expect(nicknameIn() == "kept", name+": rolling back to the caller's savepoint undoes exactly the caller's later write, got "+nicknameIn())
	}
	_, err = qtx.UpdateUserProfile(ctx, gen.UpdateUserProfileParams{ID: 2, Nickname: sqletch.Present(optional.Some("usable"))})
	die(err)
	expect(nicknameIn() == "usable", "the caller's transaction stays usable")
	die(tx.Rollback(ctx))

	// A DBTX that cannot begin a transaction never runs ANALYZE.
	_, err = gen.New(noBegin{conn}).ExplainSearchUsers(ctx, searchArg, sqletchruntime.ExplainOptions{Analyze: true})
	expect(errors.Is(err, sqletchruntime.ErrExplainNoTx), "ANALYZE without a transaction is refused")
	_, err = gen.New(noBegin{conn}).ExplainSearchUsers(ctx, searchArg, sqletchruntime.ExplainOptions{})
	die(err)

	fmt.Println("E2E-OK")
}

// noBegin hides the connection's Begin: only the DBTX methods remain.
type noBegin struct{ gen.DBTX }
`
