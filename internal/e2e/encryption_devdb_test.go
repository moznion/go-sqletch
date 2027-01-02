//go:build devdb

package e2e_test

// Column encryption (design 28) against real engines with the real
// go-reseal: the CLI generates a package, a throwaway module compiles it
// and checks that the database holds only ciphertext, that every read path
// returns the plaintext, that NULL stays NULL, and that a stored value
// opens for its own record only.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

type encryptionDialect struct {
	yaml, runDSN         string
	integer, binary, str string // column types
	token                string // type of the record column of tokens
	annotate             bool
	requires             []string
	imports, open        string
	// tokenID and storedTokenID are Go expressions of one value: as the
	// program passes it and as the database returns it. badTokenID
	// identifies no record.
	tokenID, storedTokenID, badTokenID string
}

func TestEncryptionRoundTripPostgres(t *testing.T) {
	dsn, cleanup, err := devdb.AcquireDSN(context.Background(), devdb.Config{DSN: os.Getenv("SQLETCH_TEST_DSN"), AllowDestructive: true, ServerVersion: "16"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	runEncryptionSuite(t, t.TempDir(), encryptionDialect{
		yaml:    "dialect: postgres\nserver_version: \"16\"\ndatabase:\n  dsn: '" + dsn + "'\n",
		runDSN:  dsn,
		integer: "bigint", binary: "bytea", str: "text", token: "uuid",
		requires: []string{"github.com/jackc/pgx/v5"},
		imports:  `"github.com/jackc/pgx/v5/pgxpool"`,
		open: `
func open(ctx context.Context, dsn string) (gen.DBTX, func() error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	die(err)
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	die(err)
	return pool, func() error { _, err := pool.Exec(ctx, "SELECT 1"); return err }
}
`,
		tokenID:       `"A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11"`,
		storedTokenID: `"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"`,
		badTokenID:    `"a0eebc99"`,
	})
}

func TestEncryptionRoundTripMySQL(t *testing.T) {
	dsn, cleanup, err := devdb.AcquireMySQLDSN(context.Background(), devdb.Config{DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN"), AllowDestructive: true, ServerVersion: "8.4"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	runEncryptionSuite(t, t.TempDir(), encryptionDialect{
		yaml:    "dialect: mysql\nserver_version: \"8.4\"\ndatabase:\n  dsn: '" + dsn + "'\n",
		runDSN:  dsn,
		integer: "BIGINT", binary: "VARBINARY(500)", str: "VARCHAR(50)", token: "BINARY(4)", annotate: true,
		requires:      []string{"github.com/go-sql-driver/mysql"},
		imports:       `_ "github.com/go-sql-driver/mysql"`,
		open:          encryptionSQLOpen("mysql"),
		tokenID:       `[]byte{0, 1, 2, 0xff}`,
		storedTokenID: `[]byte{0, 1, 2, 0xff}`,
		badTokenID:    `[]byte{0, 1, 2}`, // the server would pad it
	})
}

func TestEncryptionRoundTripSQLite(t *testing.T) {
	dir := t.TempDir()
	runEncryptionSuite(t, dir, encryptionDialect{
		yaml:    "dialect: sqlite\nserver_version: \"3\"\ndatabase:\n  dsn: dev.sqlite3\n",
		runDSN:  "file:" + filepath.Join(dir, "dev.sqlite3"),
		integer: "INTEGER", binary: "BLOB", str: "TEXT", token: "TEXT", annotate: true,
		requires:      []string{"github.com/ncruces/go-sqlite3"},
		imports:       `_ "github.com/ncruces/go-sqlite3/driver"`,
		open:          encryptionSQLOpen("sqlite3"),
		tokenID:       `"Ünï-1"`,
		storedTokenID: `"Ünï-1"`,
	})
}

func encryptionSQLOpen(driver string) string {
	return `
func open(ctx context.Context, dsn string) (gen.DBTX, func() error) {
	db, err := sql.Open("` + driver + `", dsn)
	die(err)
	db.SetMaxOpenConns(1)
	return db, func() error { _, err := db.ExecContext(ctx, "SELECT 1"); return err }
}
`
}

func runEncryptionSuite(t *testing.T, dir string, d encryptionDialect) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	writeFile(t, dir, "db/schema.sql", strings.NewReplacer("INT_T", d.integer, "BIN_T", d.binary, "STR_T", d.str, "TOK_T", d.token).Replace(
		`CREATE TABLE users (tenant_id INT_T NOT NULL DEFAULT 0, id INT_T NOT NULL, email BIN_T, note BIN_T, nick STR_T, PRIMARY KEY (tenant_id, id));
CREATE TABLE posts (id INT_T PRIMARY KEY, user_id INT_T NOT NULL);
CREATE TABLE tokens (id TOK_T NOT NULL PRIMARY KEY, secret BIN_T NOT NULL);
`))
	types := map[string]string{"id": d.integer, "tenant_id": d.integer, "email": d.binary, "note": d.binary, "nick": d.str,
		"token_id": d.token, "secret": d.binary, "user_id": d.integer, "raw": d.binary, "old": d.binary}
	param := regexp.MustCompile(`[^:]:([a-z_]+)`)
	for name, q := range map[string]string{
		"AddUser :exec":       "INSERT INTO users (tenant_id, id, email, note, nick) VALUES (:tenant_id, :id, :email, :note, :nick)",
		"AddPost :exec":       "INSERT INTO posts (id, user_id) VALUES (:id, :user_id)",
		"GetUser :one":        "SELECT * FROM users WHERE tenant_id = :tenant_id AND id = :id",
		"GetEmail :maybe-one": "SELECT u.email FROM users AS u WHERE u.tenant_id = :tenant_id AND u.id = :id",
		"ListUsers :many":     "SELECT u.id, u.email AS mail, u.note FROM users AS u WHERE u.tenant_id = :tenant_id ORDER BY u.id",
		"ListPosts :many":     "SELECT p.id AS post, u.tenant_id, u.id, u.email FROM posts AS p LEFT JOIN users AS u ON u.id = p.user_id ORDER BY p.id",
		"PatchUser :execrows": "UPDATE users SET nick = nick\n@if-present(email)\n , email = :email\n@endif\nWHERE tenant_id = :tenant_id AND id = :id",
		"AddToken :exec":      "INSERT INTO tokens (id, secret) VALUES (:token_id, :secret)",
		"ListTokens :many":    "SELECT id, secret FROM tokens",
		"RawUser :one":        "SELECT email, note FROM users WHERE tenant_id = :tenant_id AND id = :id",
		"RawToken :one":       "SELECT secret FROM tokens",
		"SwapEmail :execrows": "UPDATE users SET email = :raw WHERE tenant_id = :tenant_id AND id = :id AND email = :old",
	} {
		stem, _, _ := strings.Cut(name, " ")
		src := "-- name: " + name + "\n"
		if d.annotate {
			seen := map[string]bool{}
			for _, m := range param.FindAllStringSubmatch(q, -1) {
				if !seen[m[1]] {
					seen[m[1]] = true
					src += "-- @param " + m[1] + ": " + types[m[1]] + "\n"
				}
			}
		}
		writeFile(t, dir, "queries/"+stem+".sql", src+q+";\n")
	}
	writeFile(t, dir, "sqletch.yaml", "version: 1\n"+d.yaml+`schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
encryption:
  columns:
    - {column: users.email, purpose: account.email.v1, key_name: pii, record: [tenant_id, id]}
    - {column: users.note, purpose: account.note.v1, key_name: pii, record: [tenant_id, id], type: bytes}
    - {column: tokens.secret, purpose: token.secret.v1, key_name: pii, record: [id]}
  raw_queries: [RawUser, RawToken, SwapEmail]
`)
	var out, errW bytes.Buffer
	opts := cli.RunOptions{AllowDestructive: true}
	if code := cli.Generate(ctx, filepath.Join(dir, "sqletch.yaml"), false, opts, &out, &errW); code != cli.ExitOK {
		t.Fatalf("generate: exit %d\n%s%s", code, out.String(), errW.String())
	}
	if code := cli.Check(ctx, filepath.Join(dir, "sqletch.yaml"), false, false, opts, &out, &errW); code != cli.ExitOK {
		t.Fatalf("check: exit %d\n%s%s", code, out.String(), errW.String())
	}

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	parentMod := readFile(t, repoRoot, "go.mod")
	req := ""
	for _, mod := range append([]string{"github.com/moznion/go-optional", "github.com/moznion/go-reseal"}, d.requires...) {
		m := regexp.MustCompile(regexp.QuoteMeta(mod) + ` (v[0-9A-Za-z.\-+]+)`).FindStringSubmatch(parentMod)
		if m == nil {
			t.Fatalf("%s version not found in parent go.mod", mod)
		}
		req += "\t" + mod + " " + m[1] + "\n"
	}
	writeFile(t, dir, "go.mod", "module sqletchgen\n\ngo 1.25\n\nrequire (\n"+req+
		"\tgithub.com/moznion/go-sqletch v0.0.0\n)\n\nreplace github.com/moznion/go-sqletch => "+repoRoot+"\n")
	writeFile(t, dir, "go.sum", readFile(t, repoRoot, "go.sum"))
	imports := d.imports
	if strings.Contains(d.open, "sql.Open") {
		imports = "\"database/sql\"\n\t" + imports
	}
	badToken := ""
	if d.badTokenID != "" {
		badToken = "err = q.AddToken(ctx, gen.AddTokenParams{TokenID: " + d.badTokenID + ", Secret: \"x\"})\n" +
			"\texpect(errors.Is(err, runtime.ErrRecordValue), \"a value that identifies no record: %v\", err)\n"
	}
	writeFile(t, dir, "main.go", strings.NewReplacer("//IMPORTS", imports, "//OPEN", d.open, "//BADTOKEN", badToken,
		"TOKEN_ID", d.tokenID, "STORED_TOKEN", d.storedTokenID).Replace(encryptionMain))

	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "./..."}, {"run", "."}} {
		c := exec.CommandContext(ctx, "go", args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "SQLETCH_ENCRYPTION_DSN="+d.runDSN)
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s failed: %v\n%s", strings.Join(args, " "), err, b)
		}
		if args[0] == "run" && !strings.Contains(string(b), "ENCRYPTION-OK") {
			t.Fatalf("harness did not report success:\n%s", b)
		}
	}
}

const encryptionMain = `package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"time"

	//IMPORTS
	"github.com/moznion/go-optional"
	"github.com/moznion/go-reseal"
	"github.com/moznion/go-sqletch"
	"github.com/moznion/go-sqletch/runtime"

	"sqletchgen/gen"
)

func die(err error) {
	if err != nil {
		panic(err)
	}
}

func expect(ok bool, format string, args ...any) {
	if !ok {
		panic(fmt.Sprintf(format, args...))
	}
}
//OPEN
type keys map[string][32]byte

func (k keys) Resolve(_ context.Context, id string) ([32]byte, error) {
	key, ok := k[id]
	if !ok {
		return key, errors.New("unknown key")
	}
	return key, nil
}

// usesPool needs the pool's only connection to decrypt.
type usesPool struct {
	runtime.ColumnCipher
	ping func() error
}

func (u usesPool) Decrypt(ctx context.Context, c []byte, r ...runtime.RecordIdentifier) ([]byte, error) {
	if err := u.ping(); err != nil {
		return nil, err
	}
	return u.ColumnCipher.Decrypt(ctx, c, r...)
}

func engine(current uint32) *reseal.Engine {
	meta := []reseal.KeyMetadata{
		{KeyName: "pii", KeyID: "k1", Version: 1, Status: reseal.KeyCurrent, ExpiresAt: time.Now().Add(time.Hour)},
	}
	if current == 2 {
		meta[0].Status = reseal.KeyDecryptOnly
		meta = append(meta, reseal.KeyMetadata{KeyName: "pii", KeyID: "k2", Version: 2, Status: reseal.KeyCurrent, ExpiresAt: time.Now().Add(time.Hour)})
	}
	e, err := reseal.NewStatic(reseal.StaticConfig{Metadata: meta, Keys: keys{"k1": {1}, "k2": {2}}}) // test-only keys
	die(err)
	return e
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db, ping := open(ctx, os.Getenv("SQLETCH_ENCRYPTION_DSN"))
	ciphers, err := gen.NewCiphers(engine(1))
	die(err)
	ciphers.UsersEmail = usesPool{ciphers.UsersEmail, ping}
	q := gen.New(db, ciphers)

	const mail = "ä-名前@example.com"
	note := []byte{0, 0xff, 'n'}
	add := func(tenant, id int64, email optional.Option[string], note optional.Option[[]byte]) {
		die(q.AddUser(ctx, gen.AddUserParams{TenantID: tenant, ID: id, Email: email, Note: note}))
	}
	add(7, 1, optional.Some(mail), optional.Some(note))
	add(7, 2, optional.None[string](), optional.None[[]byte]())
	add(7, 3, optional.Some(""), optional.None[[]byte]())
	add(8, 1, optional.Some(mail), optional.None[[]byte]())

	// What is stored: neither the plaintext nor equal bytes for equal values.
	raw := func(tenant, id int64) (email, note []byte) {
		r, err := q.RawUser(ctx, gen.RawUserParams{TenantID: tenant, ID: id})
		die(err)
		return r.Email.Unwrap(), r.Note.Unwrap()
	}
	stored, storedNote := raw(7, 1)
	other, _ := raw(8, 1)
	expect(len(stored) == len(mail)+45 && !bytes.Contains(stored, []byte("example")), "stored email: %q", stored)
	expect(len(storedNote) == len(note)+45 && !bytes.Contains(storedNote, note), "stored note: %q", storedNote)
	expect(!bytes.Equal(stored, other), "equal plaintexts are stored as equal bytes")

	// Every read path.
	u, err := q.GetUser(ctx, gen.GetUserParams{TenantID: 7, ID: 1})
	die(err)
	expect(u.Email.Unwrap() == mail && bytes.Equal(u.Note.Unwrap(), note), "GetUser: %+v", u)
	m, err := q.GetEmail(ctx, gen.GetEmailParams{TenantID: 8, ID: 1})
	die(err)
	expect(m.Unwrap().Email.Unwrap() == mail, "GetEmail: %+v", m)
	m, err = q.GetEmail(ctx, gen.GetEmailParams{TenantID: 9, ID: 1})
	expect(err == nil && m.IsNone(), "GetEmail without a row: %+v %v", m, err)
	add(0, 1, optional.Some(mail), optional.None[[]byte]()) // 0 is stored as it is in a column with a default
	m, err = q.GetEmail(ctx, gen.GetEmailParams{TenantID: 0, ID: 1})
	die(err)
	expect(m.Unwrap().Email.Unwrap() == mail, "GetEmail of tenant 0: %+v", m)
	list, err := q.ListUsers(ctx, gen.ListUsersParams{TenantID: 7})
	die(err)
	expect(reflect.DeepEqual(list, []gen.ListUsersRow{
		{ID: 1, Mail: optional.Some(mail), Note: optional.Some(note)},
		{ID: 2, Mail: optional.None[string](), Note: optional.None[[]byte]()},
		{ID: 3, Mail: optional.Some(""), Note: optional.None[[]byte]()},
	}), "ListUsers: %+v", list)
	die(q.AddPost(ctx, gen.AddPostParams{ID: 1, UserID: 3}))
	die(q.AddPost(ctx, gen.AddPostParams{ID: 2, UserID: 99}))
	posts, err := q.ListPosts(ctx, gen.ListPostsParams{})
	die(err)
	expect(len(posts) == 2 && posts[0].Email.Unwrap() == "" && posts[0].Email.IsSome() && posts[1].Email.IsNone(), "ListPosts: %+v", posts)

	// A patch without the value leaves it, with one it encrypts.
	patch := func(email sqletch.Omittable[optional.Option[string]]) string {
		n, err := q.PatchUser(ctx, gen.PatchUserParams{TenantID: 7, ID: 1, Email: email})
		die(err)
		_ = n // MySQL counts changed rows only
		u, err := q.GetUser(ctx, gen.GetUserParams{TenantID: 7, ID: 1})
		die(err)
		return u.Email.TakeOr("NULL")
	}
	expect(patch(sqletch.Omittable[optional.Option[string]]{}) == mail, "an omitted value changed the column")
	expect(patch(sqletch.Present(optional.Some("new"))) == "new", "patched value")
	expect(patch(sqletch.Present(optional.None[string]())) == "NULL", "patched to NULL")
	patch(sqletch.Present(optional.Some(mail)))

	// A stored value that is moved to another row does not open, and the
	// error holds neither value. No row is returned.
	mine, _ := raw(7, 1)
	swap := func(tenant int64, old, new []byte) {
		n, err := q.SwapEmail(ctx, gen.SwapEmailParams{TenantID: tenant, ID: 1, Old: old, Raw: optional.Some(new)})
		die(err)
		expect(n == 1, "SwapEmail: %d rows", n)
	}
	swap(8, other, mine)
	_, err = q.GetUser(ctx, gen.GetUserParams{TenantID: 8, ID: 1})
	expect(errors.Is(err, reseal.ErrAuthenticationFailed), "moved value: %v", err)
	rows, err := q.ListUsers(ctx, gen.ListUsersParams{TenantID: 8})
	expect(errors.Is(err, reseal.ErrAuthenticationFailed) && rows == nil, "moved value in a list: %v %v", rows, err)
	swap(8, mine, other)

	// A record value in the form of the program and of the database.
	die(q.AddToken(ctx, gen.AddTokenParams{TokenID: TOKEN_ID, Secret: "t0ken"}))
	tokens, err := q.ListTokens(ctx, gen.ListTokensParams{})
	die(err)
	expect(len(tokens) == 1 && reflect.DeepEqual(tokens[0].ID, STORED_TOKEN) && tokens[0].Secret == "t0ken", "ListTokens: %+v", tokens)
	//BADTOKEN

	// Without a cipher nothing is stored.
	err = gen.New(db, gen.Ciphers{}).AddUser(ctx, gen.AddUserParams{TenantID: 9, ID: 1, Email: optional.Some("plain")})
	expect(errors.Is(err, runtime.ErrNoCipher), "no cipher: %v", err)
	m, err = q.GetEmail(ctx, gen.GetEmailParams{TenantID: 9, ID: 1})
	expect(err == nil && m.IsNone(), "a row was stored without a cipher: %+v %v", m, err)

	// Key rotation with raw queries.
	next, err := gen.NewCiphers(engine(2))
	die(err)
	q2 := gen.New(db, next)
	before, _ := raw(7, 1)
	stale, err := next.UsersEmail.NeedsRotation(ctx, before)
	expect(err == nil && stale, "NeedsRotation before: %v %v", stale, err)
	ids, err := runtime.RecordIdentifiers(runtime.RecordInt("tenant_id", int64(7)), runtime.RecordInt("id", int64(1)))
	die(err)
	after, err := next.UsersEmail.Reencrypt(ctx, before, ids...)
	die(err)
	swap(7, before, after)
	stale, err = next.UsersEmail.NeedsRotation(ctx, after)
	expect(err == nil && !stale, "NeedsRotation after: %v %v", stale, err)
	u, err = q2.GetUser(ctx, gen.GetUserParams{TenantID: 7, ID: 1})
	die(err)
	expect(u.Email.Unwrap() == mail, "after the rotation: %+v", u)

	fmt.Println("ENCRYPTION-OK")
}
`
