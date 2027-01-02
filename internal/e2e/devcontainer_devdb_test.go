//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"database/sql"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

// The dev-database containers sqletch starts hold the project's schema
// while a run lasts. Two rules keep them from the network (design 04
// §2.2): the published ports are bound to loopback when the Docker
// daemon runs on this machine, and the password is random per
// container. Docker's own view of the container is the judge here,
// never what sqletch asked for.

// sessionLabel is the label testcontainers puts on every container this
// process starts.
const sessionLabel = "org.testcontainers.sessionId"

func dockerClient(t *testing.T, ctx context.Context) *testcontainers.DockerClient {
	t.Helper()
	cl, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}

// sessionContainers lists the running containers of this process.
func sessionContainers(ctx context.Context, cl *testcontainers.DockerClient) ([]container.Summary, error) {
	res, err := cl.ContainerList(ctx, client.ContainerListOptions{
		Filters: make(client.Filters).Add("label", sessionLabel+"="+testcontainers.SessionID()),
	})
	return res.Items, err
}

func isLoopbackName(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// assertLoopbackOnly finds the container that publishes hostPort and
// requires that port to be its only published one and to be bound to a
// loopback address: in the request (HostConfig), in the running state
// (NetworkSettings) and in the list summary.
func assertLoopbackOnly(t *testing.T, ctx context.Context, hostPort string) {
	t.Helper()
	cl := dockerClient(t, ctx)
	items, err := sessionContainers(ctx, cl)
	if err != nil {
		t.Fatal(err)
	}
	var found *container.Summary
	for i := range items {
		for _, p := range items[i].Ports {
			if p.PublicPort != 0 && strconv.Itoa(int(p.PublicPort)) == hostPort {
				found = &items[i]
			}
		}
	}
	if found == nil {
		t.Fatalf("no container of this session publishes port %s", hostPort)
	}
	published := 0
	for _, p := range found.Ports {
		if p.PublicPort == 0 {
			continue
		}
		published++
		if !p.IP.Unmap().IsLoopback() {
			t.Errorf("container port %d/%s is published on %s:%d, want a loopback address", p.PrivatePort, p.Type, p.IP, p.PublicPort)
		}
	}
	if published != 1 {
		t.Errorf("the container publishes %d ports, want the one sqletch connects to", published)
	}
	insp, err := cl.ContainerInspect(ctx, found.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(insp.Container.HostConfig.PortBindings) == 0 {
		t.Fatal("HostConfig.PortBindings is empty")
	}
	for port, bindings := range insp.Container.HostConfig.PortBindings {
		for _, b := range bindings {
			if !b.HostIP.IsValid() || !b.HostIP.Unmap().IsLoopback() {
				t.Errorf("HostConfig.PortBindings[%s].HostIP = %q, want a loopback address", port, b.HostIP)
			}
		}
	}
	for port, bindings := range insp.Container.NetworkSettings.Ports {
		for _, b := range bindings {
			if !b.HostIP.IsValid() || !b.HostIP.Unmap().IsLoopback() {
				t.Errorf("NetworkSettings.Ports[%s].HostIP = %q, want a loopback address", port, b.HostIP)
			}
		}
	}
}

// assertRandomPassword requires a password that is not one of the
// fixed strings and is long enough to hold 128 random bits in an
// alphabet that needs no escaping.
func assertRandomPassword(t *testing.T, password string) {
	t.Helper()
	if password == "sqletch" || password == "test" || password == "postgres" {
		t.Errorf("the container uses a fixed password")
	}
	if len(password) < 32 {
		t.Errorf("password has %d characters, want at least 32 (128 bits in hex)", len(password))
	}
	for _, r := range password {
		if (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			t.Errorf("password holds a character outside [0-9A-Za-z]")
			break
		}
	}
}

func TestDevContainer_Postgres_LoopbackAndRandomPassword(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{ServerVersion: "16"})
	defer cleanup()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("parse the container DSN")
	}
	assertRandomPassword(t, cfg.Password)
	if !isLoopbackName(cfg.Host) {
		t.Skipf("the Docker daemon publishes ports at %s, not on this machine: the ports stay on all interfaces there", cfg.Host)
	}
	assertLoopbackOnly(t, ctx, strconv.Itoa(int(cfg.Port)))

	// The password sqletch used to set no longer authenticates.
	fixed := cfg.Copy()
	fixed.Password = "sqletch"
	conn, err := pgx.ConnectConfig(ctx, fixed)
	if err == nil {
		_ = conn.Close(ctx)
		t.Fatal("the fixed password \"sqletch\" still authenticates")
	}
	if !strings.Contains(err.Error(), "28P01") {
		t.Errorf("want an authentication failure (28P01), got another error class: %T", err)
	}
	// The container's own password does.
	conn, err = pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal("the container password must authenticate")
	}
	_ = conn.Close(ctx)

	// A second container gets another password.
	dsn2, cleanup2, err := devdb.AcquireDSN(ctx, devdb.Config{ServerVersion: "16"})
	defer cleanup2()
	if err != nil {
		t.Fatal(err)
	}
	cfg2, err := pgx.ParseConfig(dsn2)
	if err != nil {
		t.Fatal("parse the second container DSN")
	}
	if cfg2.Password == cfg.Password {
		t.Error("two containers share one password")
	}
}

func TestDevContainer_MySQL_LoopbackAndRandomPassword(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{ServerVersion: "8.4"})
	defer cleanup()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := sqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("parse the container DSN")
	}
	assertRandomPassword(t, cfg.Passwd)
	host, port, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		t.Fatal(err)
	}
	if !isLoopbackName(host) {
		t.Skipf("the Docker daemon publishes ports at %s, not on this machine: the ports stay on all interfaces there", host)
	}
	assertLoopbackOnly(t, ctx, port)

	// Neither the application user nor root accepts the fixed password.
	for _, user := range []string{cfg.User, "root"} {
		fixed := cfg.Clone()
		fixed.User, fixed.Passwd = user, "sqletch"
		db, err := sql.Open("mysql", fixed.FormatDSN())
		if err != nil {
			t.Fatal(err)
		}
		err = db.PingContext(ctx)
		_ = db.Close()
		if err == nil {
			t.Fatalf("the fixed password \"sqletch\" still authenticates as %s", user)
		}
		if !strings.Contains(err.Error(), "1045") {
			t.Errorf("user %s: want an access-denied error (1045), got another error class: %T", user, err)
		}
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.PingContext(ctx); err != nil {
		t.Fatal("the container password must authenticate")
	}
}

// passwordWatch collects the passwords of every container this process
// runs while a pipeline run lasts: the pipeline keeps its container to
// itself, so Docker is asked.
type passwordWatch struct {
	mu        sync.Mutex
	passwords map[string]bool
	stop      chan struct{}
	done      chan struct{}
}

func watchPasswords(t *testing.T, ctx context.Context) *passwordWatch {
	t.Helper()
	cl := dockerClient(t, ctx)
	w := &passwordWatch{passwords: map[string]bool{}, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		seen := map[string]bool{}
		for {
			select {
			case <-w.stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			items, err := sessionContainers(ctx, cl)
			if err != nil {
				continue
			}
			for _, it := range items {
				if seen[it.ID] {
					continue
				}
				insp, err := cl.ContainerInspect(ctx, it.ID, client.ContainerInspectOptions{})
				if err != nil || insp.Container.Config == nil {
					continue
				}
				seen[it.ID] = true
				for _, env := range insp.Container.Config.Env {
					for _, key := range []string{"POSTGRES_PASSWORD=", "MYSQL_PASSWORD=", "MYSQL_ROOT_PASSWORD="} {
						if v, ok := strings.CutPrefix(env, key); ok && v != "" {
							w.mu.Lock()
							w.passwords[v] = true
							w.mu.Unlock()
						}
					}
				}
			}
		}
	}()
	return w
}

func (w *passwordWatch) finish() []string {
	close(w.stop)
	<-w.done
	var out []string
	for p := range w.passwords {
		out = append(out, p)
	}
	return out
}

// A container password must not reach anything a run leaves behind:
// stdout, stderr (diagnostics and acquisition errors included), the
// cache tree, the generated files.
func TestDevContainer_PasswordNeverPrinted(t *testing.T) {
	const pgQuery = "-- name: ListThings :many\nSELECT id, label FROM things LIMIT 10;\n"
	cases := []struct {
		name, dialect, version, schema, badSchema string
	}{
		{"postgres", "postgres", "16",
			"CREATE TABLE things (id BIGINT PRIMARY KEY, label TEXT);\n",
			"CREATE TABLE things (id BIGINT PRIMARY KEY, label NOSUCHTYPE);\n"},
		{"mysql", "mysql", "8.4",
			"CREATE TABLE things (id BIGINT PRIMARY KEY, label TEXT);\n",
			"CREATE TABLE things (id BIGINT PRIMARY KEY, label NOSUCHTYPE);\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			dir := t.TempDir()
			writeFile(t, dir, "db/schema.sql", tc.schema)
			writeFile(t, dir, "queries/things.sql", pgQuery)
			config := func(version string) string {
				return "version: 1\ndialect: " + tc.dialect + "\nserver_version: \"" + version + "\"\n" +
					"schema:\n  files: [db/schema.sql]\n" +
					"targets:\n  - queries: [queries/*.sql]\n    output:\n      package: gen\n      path: gen\n" +
					"cache:\n  path: .sqletch/cache\n"
			}
			configPath := filepath.Join(dir, "sqletch.yaml")
			var printed bytes.Buffer
			run := func(what string, wantOK bool, f func(out, errW *bytes.Buffer) int) {
				t.Helper()
				var out, errW bytes.Buffer
				code := f(&out, &errW)
				printed.WriteString(out.String())
				printed.WriteString(errW.String())
				if (code == cli.ExitOK) != wantOK {
					t.Fatalf("%s: exit %d, want ok=%v\n%s%s", what, code, wantOK, out.String(), errW.String())
				}
			}

			w := watchPasswords(t, ctx)
			// 1. A cold generate fills the cache and writes the package.
			writeFile(t, dir, "sqletch.yaml", config(tc.version))
			run("cold generate", true, func(out, errW *bytes.Buffer) int {
				return cli.Generate(ctx, configPath, false, cli.RunOptions{}, out, errW)
			})
			if !strings.Contains(printed.String(), "offline: no") {
				t.Fatalf("the cold generate must have used a container:\n%s", printed.String())
			}
			// 2. JSON diagnostics of an exhaustive check (always connects).
			run("check --exhaustive", true, func(out, errW *bytes.Buffer) int {
				return cli.Check(ctx, configPath, true, true, cli.RunOptions{}, out, errW)
			})
			// 3. explain --analyze prints plans from the container.
			run("explain --analyze", true, func(out, errW *bytes.Buffer) int {
				return cli.Explain(ctx, configPath, []string{"ListThings"}, cli.ExplainOptions{Analyze: true}, out, errW)
			})
			// 4. A schema the server refuses: an acquisition error.
			writeFile(t, dir, "db/schema.sql", tc.badSchema)
			run("generate with a refused schema", false, func(out, errW *bytes.Buffer) int {
				return cli.Generate(ctx, configPath, false, cli.RunOptions{}, out, errW)
			})
			passwords := w.finish()

			if len(passwords) == 0 {
				t.Fatal("no container password was observed: the test proved nothing")
			}
			for _, p := range passwords {
				assertRandomPassword(t, p)
				if strings.Contains(printed.String(), p) {
					t.Errorf("a container password appears in stdout/stderr:\n%s", strings.ReplaceAll(printed.String(), p, "<PASSWORD>"))
				}
			}
			files := 0
			err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				files++
				b, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				for _, p := range passwords {
					if bytes.Contains(b, []byte(p)) || bytes.Contains(b, []byte(url.QueryEscape(p))) {
						t.Errorf("a container password appears in %s", path)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, must := range []string{".sqletch/cache/catalog.json", "gen/db.gen.go"} {
				if _, err := os.Stat(filepath.Join(dir, must)); err != nil {
					t.Fatalf("the run left no %s: %v", must, err)
				}
			}
			if files < 5 {
				t.Fatalf("only %d files inspected", files)
			}
		})
	}
}
