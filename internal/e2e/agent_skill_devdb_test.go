//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"fmt"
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

// TestAgentSkillOnPostgres runs skills/sqletch/SKILL.md the way an agent
// would use it: its templates, verbatim, generate against a real
// PostgreSQL with every shape prepared and planned, and its Go call
// sites compile against the generated package. (The unit test in
// internal/cli compiles the same templates on SQLite.)
func TestAgentSkillOnPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	skill := readFile(t, repoRoot, "skills/sqletch/SKILL.md")
	blocks := func(lang string) []string {
		var out []string
		for _, m := range regexp.MustCompile("(?ms)^```"+lang+"\n(.*?)^```$").FindAllStringSubmatch(skill, -1) {
			out = append(out, m[1])
		}
		return out
	}

	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_DSN"),
		AllowDestructive: true,
		ServerVersion:    "16",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	dir := t.TempDir()
	writeFile(t, dir, "db/schema.sql", `CREATE TABLE users (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id  bigint NOT NULL,
    email      text NOT NULL,
    status     text NOT NULL,
    nickname   text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE organization_users (
    user_id         bigint NOT NULL REFERENCES users (id),
    organization_id bigint NOT NULL
);
`)
	queries := 0
	for i, b := range blocks("sql") {
		if strings.Contains(b, "-- @param ") {
			continue // the MySQL/SQLite annotation example
		}
		writeFile(t, dir, fmt.Sprintf("queries/block%02d.sql", i+1), b)
		queries++
	}
	if queries < 6 {
		t.Fatalf("found %d PostgreSQL templates, want at least 6", queries)
	}
	writeFile(t, dir, "sqletch.yaml", `version: 1
dialect: postgres
server_version: "16"
database:
  dsn: `+dsn+`
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output: {package: gen, path: gen}
`)
	configPath := filepath.Join(dir, "sqletch.yaml")
	opts := cli.RunOptions{AllowDestructive: true}
	var out, errW bytes.Buffer
	if code := cli.Generate(ctx, configPath, false, opts, &out, &errW); code != cli.ExitOK {
		t.Fatalf("generate: exit %d\n%s%s", code, out.String(), errW.String())
	}
	if code := cli.Check(ctx, configPath, true, false, opts, &out, &errW); code != cli.ExitOK {
		t.Fatalf("check --exhaustive: exit %d\n%s%s", code, out.String(), errW.String())
	}
	if rest := withoutAccountWarning(errW.String()); rest != "" {
		t.Errorf("unexpected diagnostics:\n%s", rest)
	}

	goBlocks := blocks("go")
	if len(goBlocks) != 1 {
		t.Fatalf("found %d go blocks, want 1", len(goBlocks))
	}
	writeFile(t, dir, "usage.go", `package usage

import (
	"context"

	"github.com/moznion/go-optional"
	"github.com/moznion/go-sqletch"
	"github.com/moznion/go-sqletch/runtime"

	"sqletchgen/gen"
)

func usage(ctx context.Context, db gen.DBTX) error {
`+goBlocks[0]+`
	_, _, _, _ = users, n, sorted, filtered
	return err
}

var _ = usage
`)
	parentMod := readFile(t, repoRoot, "go.mod")
	version := func(mod string) string {
		m := regexp.MustCompile(regexp.QuoteMeta(mod) + ` (v[0-9A-Za-z.\-+]+)`).FindStringSubmatch(parentMod)
		if m == nil {
			t.Fatalf("%s not found in go.mod", mod)
		}
		return mod + " " + m[1]
	}
	writeFile(t, dir, "go.mod", "module sqletchgen\n\ngo 1.24\n\nrequire (\n\t"+
		version("github.com/jackc/pgx/v5")+"\n\t"+
		version("github.com/moznion/go-optional")+"\n"+
		"\tgithub.com/moznion/go-sqletch v0.0.0\n)\n\n"+
		"replace github.com/moznion/go-sqletch => "+repoRoot+"\n")
	writeFile(t, dir, "go.sum", readFile(t, repoRoot, "go.sum"))
	for _, args := range [][]string{{"mod", "tidy"}, {"build", "./..."}} {
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, b)
		}
	}
}
