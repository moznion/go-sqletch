package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// The agent skill (skills/sqletch/SKILL.md) is copied into other
// repositories, where an agent follows it literally. A template in it
// that no longer compiles is therefore a defect of the same kind as a
// broken example project, and these tests compile it the same way.

const agentSkillPath = "../../skills/sqletch/SKILL.md"

const agentSkillSchema = `CREATE TABLE users (
    id         INTEGER PRIMARY KEY,
    tenant_id  INTEGER NOT NULL,
    email      TEXT NOT NULL,
    status     TEXT NOT NULL,
    nickname   TEXT,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE organization_users (
    user_id         INTEGER NOT NULL,
    organization_id INTEGER NOT NULL
);
`

// agentSkillParamTypes are the SQLite types of every parameter the
// skill's PostgreSQL-flavored examples bind. Naming one a query does
// not bind is a diagnostic, so each query gets only its own.
var agentSkillParamTypes = []struct{ name, typ string }{
	{"organization_id", "integer"},
	{"status", "text"},
	{"created_from", "datetime"},
	{"created_to", "datetime"},
	{"limit", "integer"},
	{"email", "text"},
	{"nickname", "text"},
	{"id", "integer"},
	{"tenant_id", "integer"},
	{"scope_tenant_id", "integer"},
	{"scope_status", "text"},
	{"statuses", "text"},
}

func readAgentSkill(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(agentSkillPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func agentSkillBlocks(skill, lang string) []string {
	var blocks []string
	re := regexp.MustCompile("(?ms)^```" + lang + "\n(.*?)^```$")
	for _, m := range re.FindAllStringSubmatch(skill, -1) {
		blocks = append(blocks, m[1])
	}
	return blocks
}

// withSQLiteParamHints applies the skill's own instruction ("on MySQL
// and SQLite, add the annotations") to a block written for PostgreSQL.
func withSQLiteParamHints(block string) string {
	if strings.Contains(block, "-- @param ") {
		return block
	}
	header, body, _ := strings.Cut(block, "\n")
	var hints strings.Builder
	for _, p := range agentSkillParamTypes {
		if regexp.MustCompile(`:` + p.name + `\b`).MatchString(body) {
			fmt.Fprintf(&hints, "-- @param %s: %s\n", p.name, p.typ)
		}
	}
	return header + "\n" + hints.String() + body
}

func TestAgentSkill_TemplatesCompile(t *testing.T) {
	blocks := agentSkillBlocks(readAgentSkill(t), "sql")
	if len(blocks) < 7 {
		t.Fatalf("found %d sql blocks, want at least 7: is the extraction broken?", len(blocks))
	}
	dir := t.TempDir()
	files := map[string]string{
		"db/schema.sql": agentSkillSchema,
		"sqletch.yaml": `version: 1
dialect: sqlite
server_version: "3"
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output: {package: gen, path: gen}
lint: true
`,
	}
	for i, b := range blocks {
		files[fmt.Sprintf("queries/block%02d.sql", i+1)] = withSQLiteParamHints(b)
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, diags := config.Load(filepath.Join(dir, "sqletch.yaml"))
	if len(diags) != 0 {
		t.Fatalf("config: %v", diags)
	}
	// check compares the generated files too (SQLETCH323), so the
	// project is generated first, as the skill's workflow says.
	mustGenerate(t, cfg)
	res, err := Run(context.Background(), cfg, ModeCheckExhaustive, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range res.Diags {
		// The one deliberate exception: a count per status has no LIMIT.
		if d.Code == diagnostics.CodePerfManyNoLimit && strings.Contains(string(res.Sources[d.Span.File]), "CountUsersByStatus") {
			continue
		}
		t.Errorf("%s:%d: %s: %s", filepath.Base(d.Span.File), d.Span.Start, d.Code, d.Message)
	}
	if res.QueryCount != len(blocks) {
		t.Errorf("compiled %d queries from %d blocks", res.QueryCount, len(blocks))
	}
}

func TestAgentSkill_ConfigLoads(t *testing.T) {
	blocks := agentSkillBlocks(readAgentSkill(t), "yaml")
	if len(blocks) != 1 {
		t.Fatalf("found %d yaml blocks, want 1", len(blocks))
	}
	path := filepath.Join(t.TempDir(), "sqletch.yaml")
	if err := os.WriteFile(path, []byte(blocks[0]), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, diags := config.Load(path); len(diags) != 0 {
		t.Errorf("the skill's sqletch.yaml is rejected: %v", diags)
	}
}

// Every code and manual chapter the skill names must exist: an agent
// cannot tell a stale reference from a typo of its own.
func TestAgentSkill_ReferencesExist(t *testing.T) {
	skill := readAgentSkill(t)
	manual, err := os.ReadFile("../../docs/manual/08-diagnostics.md")
	if err != nil {
		t.Fatal(err)
	}
	codes := regexp.MustCompile(`SQLETCHL?[0-9]{3}`).FindAllString(skill, -1)
	if len(codes) < 10 {
		t.Fatalf("found only %d codes", len(codes))
	}
	for _, code := range codes {
		if !strings.Contains(string(manual), "| "+code+" |") {
			t.Errorf("%s is not a documented diagnostic", code)
		}
	}
	chapters := regexp.MustCompile("`([0-9]{2}-[a-z0-9-]+\\.md)`").FindAllStringSubmatch(skill, -1)
	if len(chapters) < 5 {
		t.Fatalf("found only %d manual chapters", len(chapters))
	}
	for _, m := range chapters {
		if _, err := os.Stat(filepath.Join("../../docs/manual", m[1])); err != nil {
			t.Errorf("manual chapter: %v", err)
		}
	}
}

// The Agent Skills specification: name matches the directory, and the
// description is at most 1024 characters.
func TestAgentSkill_Frontmatter(t *testing.T) {
	m := regexp.MustCompile(`(?s)\A---\nname: ([a-z0-9-]+)\ndescription: ([^\n]+)\n---\n`).FindStringSubmatch(readAgentSkill(t))
	if m == nil {
		t.Fatal("frontmatter must be exactly name and a single-line description")
	}
	if want := filepath.Base(filepath.Dir(agentSkillPath)); m[1] != want {
		t.Errorf("name %q must match the directory %q", m[1], want)
	}
	if n := len([]rune(m[2])); n > 1024 {
		t.Errorf("description is %d characters, the limit is 1024", n)
	}
	// An unquoted YAML scalar ends at ": " or " #".
	if strings.Contains(m[2], ": ") || strings.Contains(m[2], " #") {
		t.Error("description is an unquoted YAML scalar and must not contain \": \" or \" #\"")
	}
}
