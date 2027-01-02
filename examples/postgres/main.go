// The examples app exercises the generated API end to end. Regenerate
// with `go generate ./...`; it needs Docker only when the committed cache
// lacks an answer.
package main

//go:generate go run github.com/moznion/go-sqletch/cmd/sqletch generate --config sqletch.yaml

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch"
	gen "github.com/moznion/go-sqletch/examples/postgres/gen"
	"github.com/moznion/go-sqletch/runtime"
)

func main() {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("SQLETCH_DSN"))
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()

	q := gen.New(conn)
	q.OnQuery(func(shapeKey, sql string) {
		log.Printf("shape %s:\n%s", shapeKey, sql)
	})

	users, err := q.SearchUsers(ctx, gen.SearchUsersParams{
		Status: sqletch.Present("active"),
		Sort:   gen.SearchUsersSortCreatedAtDesc,
		Limit:  20,
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, u := range users {
		fmt.Printf("%d\t%s\t%s\n", u.ID, u.Email, u.Status)
	}

	// :maybe-one — "no row" is a normal outcome (None), not an error.
	found, err := q.FindUserByEmail(ctx, gen.FindUserByEmailParams{Email: "alice@example.com"})
	if err != nil {
		log.Fatal(err)
	}
	if u, err := found.Take(); err == nil {
		fmt.Printf("found: %s (nickname %q)\n", u.Email, u.Nickname.TakeOr("<none>"))
	} else {
		fmt.Println("no such user")
	}

	// v0.3: typed filters cross the repository boundary as values —
	// never as SQL strings (@filter-tree!).
	scoped, err := q.FilterUsers(ctx, gen.And(
		gen.FilterUsersTenant(1),
		gen.FilterUsersStatusEq("active"),
	), gen.FilterUsersParams{
		Limit: 20,
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("scoped: %d users\n", len(scoped))

	// The `!` in @filter-tree!(scope) makes the filter required, and the
	// scope is an argument of a value type, so the two ways to forget it
	// are both refused. Omitting it does not compile:
	//
	//	q.FilterUsers(ctx, gen.FilterUsersParams{Limit: 20})
	//	→ not enough arguments in call to q.FilterUsers
	//
	// and neither does the shape a forgotten scope usually takes:
	//
	//	q.FilterUsers(ctx, nil, gen.FilterUsersParams{Limit: 20})
	//	→ cannot use nil as gen.FilterUsersScope value in argument to q.FilterUsers
	//
	// What is left is the zero Tree, which nobody writes by accident. It
	// fails before any SQL is sent…
	if _, err := q.FilterUsers(ctx, gen.FilterUsersScope{}, gen.FilterUsersParams{Limit: 20}); !errors.Is(err, runtime.ErrFilterRequired) {
		log.Fatalf("expected ErrFilterRequired, got %v", err)
	}
	// …and deliberately unfiltered access is one greppable call.
	unscoped, err := q.FilterUsers(ctx, gen.FilterUsersUnscoped(), gen.FilterUsersParams{
		Limit: 20, // renders TRUE
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("unscoped: %d users\n", len(unscoped))

	// v0.3: caller-chosen multi-key sort over a closed key set. A
	// selection fixed in the source is a key chain: adding a key twice
	// does not compile.
	sorted, err := q.ListUsersSorted(ctx, gen.ListUsersSortedParams{
		IncludeBanned: false,
		Sort: gen.ListUsersSortedSortByCreatedAt(
			gen.ListUsersSortedSortByEmail(gen.NewListUsersSortedSortOrder(), runtime.Desc),
			runtime.Asc,
		).Keys(),
		Limit: 20,
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("sorted: %d users\n", len(sorted))

	// A selection computed at run time (a data grid's sort state) is a
	// slice of key constants; a repeated key is runtime.ErrOrderKey.
	fromUI := []gen.ListUsersSortedSortKey{
		gen.ListUsersSortedSortEmailDesc,
		gen.ListUsersSortedSortCreatedAtAsc,
	}
	sorted, err = q.ListUsersSorted(ctx, gen.ListUsersSortedParams{Sort: fromUI, Limit: 20})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("sorted (slice): %d users\n", len(sorted))
}
