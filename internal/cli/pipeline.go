// Package cli implements the sqletch commands as testable functions;
// cmd/sqletch is thin cobra wiring over these. The pipeline here is
// the cache-aware flow of docs/design/04-type-oracle.md §4.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/codegen"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/encryption"
	"github.com/moznion/go-sqletch/internal/nullability"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/rules"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

// Mode selects how much of the pipeline runs.
type Mode int

const (
	ModeCheck Mode = iota
	ModeGenerate
	ModeCheckExhaustive
)

// Result carries what the commands report to the user.
type Result struct {
	Diags       []diagnostics.Diagnostic
	Sources     map[string][]byte // template path -> content (for rendering diags)
	OracleHits  int
	OracleMiss  int
	Offline     bool
	QueryCount  int
	ShapesTotal int // exhaustive mode: shapes verified against the DB
	// NativePlan: exhaustive mode ran on the native backend, whose
	// Plan is describe-validation only — the printed summary must not
	// claim EXPLAIN coverage (design 15 D2).
	NativePlan bool
}

// versionPinDiag converts a dev-database version-pin mismatch into
// SQLETCH200. It is a user mistake in sqletch.yaml, not an environment
// failure, so it belongs in the diagnostic stream — coded, attached to
// the config file, and carried by `--json` to editors.
func versionPinDiag(cfg config.Config, err error) (diagnostics.Diagnostic, bool) {
	var vme *devdb.VersionMismatchError
	if !errors.As(err, &vme) {
		return diagnostics.Diagnostic{}, false
	}
	d := diagnostics.Errorf(diagnostics.CodeServerVersionMismatch,
		diagnostics.Span{File: cfg.Path}, "%v", vme)
	d.Hint = fmt.Sprintf("set `server_version: \"%s\"`, or point database.dsn at a matching server", vme.Actual)
	return d, true
}

// destructiveResetDiag converts devdb's refusal to use a
// user-supplied database into SQLETCH204 against the config's
// database.dsn. sqletch drops the schema before applying the schema
// files, and records the tables the database holds in the committed
// cache, so a cold run against a DSN the repo chose could wipe a
// database the developer cares about, or (with schema files that hold
// no statement) copy its schema into the cache — this is a fail-closed
// safety guard (H1), not an
// environment failure, so it belongs in the coded diagnostic stream and
// reaches `--json`/editors. The escape hatch is the --allow-destructive
// flag, deliberately not a config key: a repo-controlled key could
// disarm the guard invisibly.
func destructiveResetDiag(cfg config.Config, err error) (diagnostics.Diagnostic, bool) {
	var dre *devdb.DestructiveResetError
	if !errors.As(err, &dre) {
		return diagnostics.Diagnostic{}, false
	}
	d := diagnostics.Errorf(diagnostics.CodeDestructiveReset,
		diagnostics.Span{File: cfg.Path},
		"refusing to use the %s database at database.dsn: sqletch treats a dev database as disposable — it drops the schema before applying the schema files, which destroys data, and records the tables the database holds in the committed cache",
		dre.Server)
	d.Hint = "leave database.dsn empty to use a disposable container, or point it at a throwaway database and pass --allow-destructive to state that it is a disposable dev database (sqletch may drop and recreate its schema, and runs the schema files with all rights of the DSN's account)"
	return d, true
}

// powerfulAccountDiag warns that the schema files can reach more than the
// database that --allow-destructive speaks of. Never an error: a
// disposable server commonly has no lesser account.
func powerfulAccountDiag(cfg config.Config, why string) diagnostics.Diagnostic {
	return diagnostics.Warnf(diagnostics.CodeDestructiveReset, diagnostics.Span{File: cfg.Path},
		"the account of database.dsn %s: the schema files run with all its rights, not only on this database", why)
}

// cacheSymlinkDiag converts the cache store's refusal to write through a
// committed symlink inside the cache tree (cache.SymlinkError) into
// SQLETCH306 against the config. It is the same class as a cache.path
// that escapes the project — a committed artifact steering sqletch's
// writes outside it — so it carries the same code, as an error: the
// run fills no miss, and the preflight (Store.CheckWritable) makes sure
// the committed tree is untouched.
func cacheSymlinkDiag(cfg config.Config, err error) (diagnostics.Diagnostic, bool) {
	var se *cache.SymlinkError
	if !errors.As(err, &se) {
		return diagnostics.Diagnostic{}, false
	}
	d := diagnostics.Errorf(diagnostics.CodePathEscape,
		diagnostics.Span{File: cfg.Path},
		"cache directory %q contains a symbolic link at %s: sqletch never writes cache entries through a link, because a committed one can point anywhere outside the project",
		cfg.Cache.Path, se.Rel)
	d.Hint = fmt.Sprintf("replace %s with a real directory (or delete it) and rerun; the cache tree is sqletch's own and holds no links", path.Join(filepath.ToSlash(cfg.Cache.Path), se.Rel))
	return d, true
}

// dsnPolicyDiag converts the PostgreSQL dev-database DSN policy's
// refusal (security audit F4, design 07 "Dev-database DSN policy") into
// SQLETCH321 against the config file. Like SQLETCH204 it is a
// fail-closed guard against what a cloned repository's sqletch.yaml may
// make sqletch do with the developer's environment, so it belongs in
// the coded diagnostic stream. The DSN itself is never echoed: it may
// embed a password.
func dsnPolicyDiag(cfg config.Config, err error) (diagnostics.Diagnostic, bool) {
	var pe *postgres.DSNPolicyError
	if !errors.As(err, &pe) {
		return diagnostics.Diagnostic{}, false
	}
	d := diagnostics.Errorf(diagnostics.CodeDevDSNPolicy, diagnostics.Span{File: cfg.Path}, "%v", pe)
	d.Hint = pe.Hint()
	return d, true
}

// sqlModeDiag converts devdb's refusal of a MySQL dev database session
// whose sql_mode changes how statements are parsed into SQLETCH206
// against the config file. The oracle's answers there belong to other
// statements than the ones sqletch read, so nothing is described, and
// the refusal comes before the schema reset.
func sqlModeDiag(cfg config.Config, err error) (diagnostics.Diagnostic, bool) {
	var me *devdb.SQLModeError
	if !errors.As(err, &me) {
		return diagnostics.Diagnostic{}, false
	}
	d := diagnostics.Errorf(diagnostics.CodeDevSQLMode, diagnostics.Span{File: cfg.Path}, "%v", me)
	d.Hint = fmt.Sprintf("remove %s from the server's global sql_mode (the dev database connection takes its session sql_mode from there, not from database.dsn) and from any SET in the schema files, or leave database.dsn empty to use a disposable container",
		strings.Join(me.Modes, ", "))
	return d, true
}

// sessionDiag converts devdb's refusal of a dev database session that
// reads statements differently from sqletch, or is on another database
// than database.dsn's, into SQLETCH208 against the config file.
func sessionDiag(cfg config.Config, err error) (diagnostics.Diagnostic, bool) {
	var se *devdb.SessionError
	if !errors.As(err, &se) {
		return diagnostics.Diagnostic{}, false
	}
	d := diagnostics.Errorf(diagnostics.CodeDevSession, diagnostics.Span{File: cfg.Path}, "%v", se)
	if se.Setting == devdb.SessionDatabase {
		d.Hint = "remove the USE statement from the schema files; a file of `mysqldump --databases` has one: dump without --databases"
	} else {
		d.Hint = fmt.Sprintf("remove the statement that sets %s from the schema files, or from the defaults of the database, the account or the server", se.Setting)
	}
	return d, true
}

// acquireDiag maps the oracle-acquisition errors that are user-facing
// configuration refusals rather than environment failures.
func acquireDiag(cfg config.Config, err error) (diagnostics.Diagnostic, bool) {
	for _, f := range []func(config.Config, error) (diagnostics.Diagnostic, bool){
		versionPinDiag, destructiveResetDiag, dsnPolicyDiag, sqlModeDiag, sessionDiag,
	} {
		if d, ok := f(cfg, err); ok {
			return d, true
		}
	}
	return diagnostics.Diagnostic{}, false
}

// RunOptions carries the per-invocation switches that are not
// sqletch.yaml's business — things a user opts into for one command,
// which must stay visible on the command line rather than being
// permanently (and invisibly) disarmed in config.
type RunOptions struct {
	// AllowServerDrift accepts a committed cache whose recorded
	// generation environment disagrees with the connected server,
	// downgrading SQLETCH203 to a warning and adopting the connected
	// server in the record. The result is a cache no single
	// environment produced — deliberate, and never the default.
	AllowServerDrift bool
	// Lint overrides sqletch.yaml's `lint` for this invocation (--lint /
	// --lint=false); nil leaves the config's choice.
	Lint *bool
	// AllowDestructive states that the database at a user-supplied
	// database.dsn is a disposable dev database, letting sqletch
	// connect to it, reset (drop and recreate) its schema and record
	// what it holds. Without it every run that needs the database is
	// refused with SQLETCH204, whether or not the schema files hold a
	// statement, rather than wiping or describing a database a cloned
	// repo pointed sqletch at (H1). A database
	// sqletch provisioned itself (empty dsn → a disposable container or
	// temp file) is never gated.
	AllowDestructive bool

	// notify prints a diagnostic that must reach the user before the run
	// ends, and that Run then leaves out of its Result. Nil: it is in the
	// Result.
	notify func(diagnostics.Diagnostic)
}

type compiledQuery struct {
	q      *template.QueryTemplate // woven: every phase past scanChecks reads this
	target int                     // index into the run's resolved targets
	woven  []policy.WovenPolicy    // policy coverage (enforcement, explain)
	rs     []ast.Rendering
	// slug is the query's target spelled the way the committed cache
	// names entries (docs/design/21-cache-layout.md §3); with the query
	// name and a rendering it addresses one entry, via oracleRef.
	slug        string
	descs       []dialect.Desc
	paramTypes  map[string]dialect.TypeRef
	nullable    []bool
	nullReasons []string // parallel to nullable; explain's "why"
	// nullableParams are design 20's catalog-derived nullable value
	// parameters (optional.Option[T], None binds NULL).
	nullableParams map[string]bool
	// encryption says what generated code encrypts and decrypts (design
	// 28); nil for a query without encrypted values.
	encryption *encryption.Plan
}

// Run executes the pipeline. Diagnostics are user mistakes; the error
// return is environmental (unreadable files, DB unreachable).
func Run(ctx context.Context, cfg config.Config, mode Mode, opts RunOptions) (*Result, error) {
	res := &Result{Sources: map[string][]byte{}}
	drv := driverFor(cfg)
	profile := drv.profile
	lintOn := cfg.Lint // performance lints are opt-in (design 24 §2)
	if opts.Lint != nil {
		lintOn = *opts.Lint
	}
	frontend := drv.frontend

	// ---- schema fingerprint (offline) -----------------------------------
	schemaPaths, err := cfg.ExpandGlobs(cfg.Schema.Files)
	if err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	var schemaFiles []cache.SchemaFile // rel paths: the fingerprint inputs
	var schemaAcq []cache.SchemaFile   // as-read paths: oracle construction (diag spans)
	for _, p := range schemaPaths {
		content, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		rel, _ := filepath.Rel(cfg.Dir, p)
		schemaFiles = append(schemaFiles, cache.SchemaFile{Path: rel, Content: content})
		schemaAcq = append(schemaAcq, cache.SchemaFile{Path: p, Content: content})
	}
	fp := cache.Fingerprint(cfg.Dialect, cfg.ServerVersion, schemaFiles)
	store := cache.NewStore(cfg.Abs(cfg.Cache.Path))

	// ---- scan + catalog-free checks -------------------------------------
	// Targets resolve BEFORE scanning: which file belongs to which
	// generated package decides the scope of duplicate-name detection
	// (two packages may each define GetUser) and, later, which
	// emission each query feeds.
	resolution, targetDiags := cfg.ResolveTargets()
	res.Diags = append(res.Diags, targetDiags...)
	if diagnostics.HasErrors(res.Diags) {
		return res, nil
	}
	// Cache entries and expanded SQL are kept by output path too, and
	// collide like the directories. Here only directories that exist can be
	// compared; generate creates the others right before its first write
	// (createOutputDirs).
	if d := sharedOutputDirs(cfg, resolution.Targets); len(d) > 0 {
		res.Diags = append(res.Diags, d...)
		return res, nil
	}
	scanner := template.NewScanner(profile)
	var queries []*compiledQuery
	queryTargets := map[string][]string{} // query name -> output paths defining it
	for ti, t := range resolution.Targets {
		names := map[string]string{}
		for _, p := range t.Files {
			src, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			res.Sources[p] = src
			file, diags := scanSource(scanner, p, src)
			res.Diags = append(res.Diags, diags...)
			for _, q := range file.Queries {
				if prev, dup := names[q.Name]; dup {
					res.Diags = append(res.Diags, duplicateNameDiag(q, prev, t))
					continue
				}
				names[q.Name] = p
				queryTargets[q.Name] = append(queryTargets[q.Name], t.Path)
				res.Diags = append(res.Diags, nullOverrideConflictDiags(cfg, q)...)
				queries = append(queries, &compiledQuery{q: q, target: ti})
			}
		}
	}
	res.Diags = append(res.Diags, nameScopeDiags(cfg, queryTargets)...)
	res.QueryCount = len(queries)
	pols, polDiags := compilePolicies(drv, cfg)
	res.Diags = append(res.Diags, polDiags...)
	slugs := make([]string, len(resolution.Targets)) // per target, not per query
	for i, t := range resolution.Targets {
		slugs[i] = t.Slug()
	}
	for _, cq := range queries {
		wres, rs, d, err := scanChecks(drv, pols, cq.q, cfg.Verification.MaxShapes, lintOn)
		if err != nil {
			return nil, err
		}
		res.Diags = append(res.Diags, d...)
		cq.q = wres.Query
		cq.woven = wres.Woven
		cq.rs = rs
		cq.slug = slugs[cq.target]
	}
	if diagnostics.HasErrors(res.Diags) {
		return res, nil
	}

	// ---- oracle (cache-aware) -------------------------------------------
	cat, haveCat := store.LoadCatalog(fp)
	if mode == ModeGenerate && haveCat &&
		(catalogPredatesPolicyRecords(drv.profile, len(pols) > 0 || len(cfg.Encryption.Columns) > 0, cat) || catalogPredatesNullabilityRecord(drv.profile, cat)) {
		// generate takes the snapshot again, as for a missing catalog.
		// For a policy record: the refusal this catalog causes
		// (SQLETCH134) tells the author to run generate, and a warm
		// cache would otherwise never connect. For the nullability
		// record: the code generate writes must not narrow from facts
		// read under older rules. check must not start to need a
		// database because the committed cache is old: it keeps
		// reporting the policy refusal, and reports a catalog of an
		// older nullability record as SQLETCH207 below.
		haveCat = false
	}
	if mode == ModeCheck && haveCat {
		if d, old := staleCatalogDiag(cfg, drv.profile, cat); old {
			// One error for the one cause, and no connection: what the
			// rest of the run would say of the generated files
			// (SQLETCH323) follows from this catalog.
			res.Diags = append(res.Diags, d)
			return res, nil
		}
	}
	type miss struct {
		cq *compiledQuery
		ri int
	}
	var misses []miss
	var hits []committedEntry // what the run takes from the committed tree
	for _, cq := range queries {
		cq.descs = make([]dialect.Desc, len(cq.rs))
		for i, r := range cq.rs {
			if e, ok := loadOracleEntry(drv, store, cat, oracleRef(cq.slug, cq.q.Name, r), fp, r.SQL); ok {
				cq.descs[i] = dialect.DescFromEntry(e)
				hits = append(hits, committedEntry{cq: cq, ri: i, entry: e})
				res.OracleHits++
			} else {
				misses = append(misses, miss{cq, i})
				res.OracleMiss++
			}
		}
	}
	res.Offline = haveCat && len(misses) == 0 && mode != ModeCheckExhaustive

	verifyCommitted := mode == ModeCheckExhaustive && haveCat
	var oracle dialect.Oracle
	var oracleCleanup func()
	var adoptEnv func() error // writes env.json; set by acquireOracle
	acquireOracle := func() (dialect.Oracle, error) {
		if oracle != nil {
			return oracle, nil
		}
		var det devdb.Detected
		o, cleanup, err := drv.acquire(ctx, cfg, schemaAcq, opts.AllowDestructive, &det, func(why string) {
			d := powerfulAccountDiag(cfg, why)
			if opts.notify != nil {
				opts.notify(d)
			} else {
				res.Diags = append(res.Diags, d)
			}
		})
		if err != nil {
			return nil, err
		}
		oracleCleanup = cleanup
		// Connecting is the only moment the committed cache's
		// generation environment can be checked at all (a warm offline
		// run never gets here — design 04 §3.1). Do it before a single
		// miss is filled, so a refused drift leaves the tree untouched.
		recorded, _ := store.LoadEnv(fp)
		if d, drifted := serverDriftDiag(cfg, recorded, det.ServerVersion, opts.AllowServerDrift); drifted {
			res.Diags = append(res.Diags, d)
			if d.Severity == diagnostics.Error {
				return nil, errServerDrift
			}
		}
		// Every rendering may become a miss (a catalog epoch change
		// re-describes all of them), so check every entry's path for a
		// committed symlink before the first write: a refusal must
		// leave the tree untouched, env.json included.
		var refs []cache.OracleRef
		for _, cq := range queries {
			for _, r := range cq.rs {
				refs = append(refs, oracleRef(cq.slug, cq.q.Name, r))
			}
		}
		if err := store.CheckWritable(refs); err != nil {
			return nil, err
		}
		if mode == ModeGenerate {
			d, err := createOutputDirs(cfg, resolution.Targets)
			if err != nil {
				return nil, err
			}
			if len(d) > 0 {
				res.Diags = append(res.Diags, d...)
				return nil, errSharedOutputDir
			}
		}
		// check --exhaustive first re-verifies the committed tree and
		// must leave it as it was on a mismatch, a missing env.json
		// included: there the record is adopted once the verification
		// has passed.
		adoptEnv = func() error { return store.SaveEnv(envRecord(cfg, fp, det.ServerVersion)) }
		if !verifyCommitted {
			if err := adoptEnv(); err != nil {
				return nil, err
			}
		}
		oracle = o
		return oracle, nil
	}
	defer func() {
		if oracleCleanup != nil {
			oracleCleanup()
		}
	}()

	// connect acquires the oracle and turns the acquisition failures
	// that are the user's to fix into diagnostics (ok=false: stop the
	// run, res.Diags says why).
	connect := func() (dialect.Oracle, bool, error) {
		o, err := acquireOracle()
		if err == nil {
			return o, true, nil
		}
		if errors.Is(err, errServerDrift) || errors.Is(err, errSharedOutputDir) {
			return nil, false, nil // SQLETCH203 or 315 is already in res.Diags
		}
		d, ok := acquireDiag(cfg, err)
		if !ok {
			d, ok = nativeDDLDiag(err)
		}
		if !ok {
			d, ok = sqliteFileAccessDiag(err)
		}
		if !ok {
			d, ok = cacheSymlinkDiag(cfg, err)
		}
		if ok {
			res.Diags = append(res.Diags, d)
			for _, f := range schemaAcq { // the line and excerpt of a schema statement
				if f.Path == d.Span.File {
					res.Sources[f.Path] = f.Content
				}
			}
			return nil, false, nil
		}
		return nil, false, err
	}

	// check --exhaustive re-verifies the committed cache (design 04
	// §4.1): the catalog against a live snapshot, every committed entry
	// the run uses against a fresh Describe. It runs before anything
	// below can adopt a snapshot or fill a miss, so a mismatch
	// (SQLETCH205) leaves the tree as it was committed.
	var liveCat *cache.Catalog
	if verifyCommitted {
		o, ok, err := connect()
		if err != nil {
			return nil, err
		}
		if !ok {
			return res, nil
		}
		if liveCat, err = o.Snapshot(ctx); err != nil {
			return nil, err
		}
		liveCat.SchemaFP = fp
		d, err := verifyCommittedCache(ctx, drv, cfg, o, cat, liveCat, hits)
		if err != nil {
			return nil, err
		}
		res.Diags = append(res.Diags, d...)
		if diagnostics.HasErrors(res.Diags) {
			return res, nil
		}
		if err := adoptEnv(); err != nil {
			if d, ok := cacheSymlinkDiag(cfg, err); ok {
				res.Diags = append(res.Diags, d)
				return res, nil
			}
			return nil, err
		}
	}

	if !haveCat || len(misses) > 0 {
		o, ok, err := connect()
		if err != nil {
			return nil, err
		}
		if !ok {
			return res, nil
		}
		// The catalog and every entry this run uses must come from ONE
		// database epoch: provenance (SrcRel) and user-defined type OIDs
		// key on object identities, and a reset dev database — every
		// connected run against a configured PostgreSQL DSN — assigns
		// fresh ones. Snapshot the live database and keep the committed
		// hits only when the committed catalog is byte-identical to it
		// (a fresh container, MySQL and SQLite always are); otherwise
		// adopt the snapshot and re-describe every rendering.
		if liveCat == nil {
			if liveCat, err = o.Snapshot(ctx); err != nil {
				return nil, err
			}
			liveCat.SchemaFP = fp
		}
		if !haveCat || !sameCatalog(cat, liveCat) {
			cat = liveCat
			if err := store.SaveCatalog(cat); err != nil {
				if d, ok := cacheSymlinkDiag(cfg, err); ok {
					res.Diags = append(res.Diags, d)
					return res, nil
				}
				return nil, err
			}
			misses = misses[:0]
			for _, cq := range queries {
				for i := range cq.rs {
					misses = append(misses, miss{cq, i})
				}
			}
			res.OracleMiss += res.OracleHits
			res.OracleHits = 0
		}
		rejected := map[*compiledQuery]bool{}
		for _, m := range misses {
			r := m.cq.rs[m.ri]
			if r.Kind == ast.RenderInteraction && rejected[m.cq] {
				continue // most likely the same cause once more
			}
			desc, err := o.Describe(ctx, r.SQL)
			if err != nil {
				rejected[m.cq] = true
				res.Diags = append(res.Diags, oracleDiag(m.cq.q, r, err))
				continue
			}
			m.cq.descs[m.ri] = desc
			if err := store.SaveOracle(oracleRef(m.cq.slug, m.cq.q.Name, r), dialect.EntryFromDesc(fp, r.SQL, desc)); err != nil {
				if d, ok := cacheSymlinkDiag(cfg, err); ok {
					res.Diags = append(res.Diags, d)
					return res, nil
				}
				return nil, err
			}
		}
	}
	if diagnostics.HasErrors(res.Diags) {
		return res, nil
	}

	// ---- catalog-dependent checks, types, nullability -------------------
	rel := policy.NewCatalogRelations(drv.profile, cat) // cat is settled for the run
	// The policy set against the snapshot and every query of the run,
	// once per run (SQLETCH136).
	res.Diags = append(res.Diags, policy.UnknownDesignations(pols, rel, func() map[string]bool {
		keys := map[string]bool{}
		for _, cq := range queries {
			if !queriedRelations(drv, cq.rs, keys) {
				return nil
			}
		}
		return keys
	}, cfg.Path)...)
	res.Diags = append(res.Diags, policy.ShadowedTableFunctions(drv.profile, drv.frontend, pols, rel, cfg.Path)...)
	enc, encDiags := compileEncryption(drv, cfg, cat)
	res.Diags = append(res.Diags, encDiags...)
	res.Diags = append(res.Diags, unknownRawQueries(cfg, queryTargets)...)
	for _, cq := range queries {
		found, d, err := resolvedChecks(drv, cfg.Dialect, pols, cq.q, cq.rs, cq.descs, rel, enc, lintOn)
		if err != nil {
			return nil, err
		}
		res.Diags = append(res.Diags, d...)
		cq.paramTypes = found.paramTypes
		cq.encryption = found.encryption
		// Design 20: parameters writing only nullable columns become
		// Option[T]. It emits no diagnostics, so it lives beside the P5
		// result analysis rather than in resolvedChecks (whose only
		// product the LSP consumes is diagnostics).
		maxTree, err := frontend.Parse(cq.rs[0].SQL)
		if err != nil {
			return nil, fmt.Errorf("internal: maximal rendering re-parse: %w", err)
		}
		cq.nullableParams = rules.DeriveNullableParams(profile, cq.q, cq.rs[0], maxTree, cat)
		verdicts, err := nullability.AnalyzeAllVerdicts(profile, frontend, cq.rs, cq.descs, cat, effectiveNullOverrides(cfg, cq.q))
		if err != nil {
			return nil, err
		}
		cq.nullable = make([]bool, len(verdicts))
		cq.nullReasons = make([]string, len(verdicts))
		for i, v := range verdicts {
			cq.nullable[i] = v.Nullable
			cq.nullReasons[i] = v.Reason
		}
		res.Diags = append(res.Diags, overrideHygieneDiags(cfg, cq.q.Name, cfg.NullOverridesFor(cq.q.Name), cq.descs[0])...)
	}
	if diagnostics.HasErrors(res.Diags) {
		return res, nil
	}

	// ---- exhaustive: prepare + plan every shape -------------------------
	if mode == ModeCheckExhaustive {
		res.NativePlan = cfg.NativeOracle()
		o, ok, err := connect()
		if err != nil {
			return nil, err
		}
		if !ok {
			return res, nil
		}
		for _, cq := range queries {
			keys, truncated := shape.EnumerateExpand(cq.q, cfg.Verification.MaxShapes, drv.expandIn)
			if truncated {
				res.Diags = append(res.Diags, diagnostics.Errorf(diagnostics.CodeShapeCapReached,
					cq.q.HeaderSpan, "%s exceeds the exhaustive-check cap of %d shapes",
					cq.q.Name, cfg.Verification.MaxShapes).
					WithHint("raise verification.max_shapes in %s to give this query the budget it needs; "+
						"the cap exists so one query cannot stall the check, not to bound what may be verified",
						cfg.Path))
				continue
			}
			verified, d, err := verifyShapes(ctx, drv, o, cq.q, cq.rs, keys)
			if err != nil {
				return nil, err
			}
			res.Diags = append(res.Diags, d...)
			res.ShapesTotal += verified
		}
		if diagnostics.HasErrors(res.Diags) {
			return res, nil
		}
	}

	// ---- codegen ---------------------------------------------------------
	expandedNames := map[string]bool{}
	for _, name := range cfg.Expansion.Queries {
		if _, ok := queryTargets[name]; !ok {
			res.Diags = append(res.Diags, diagnostics.Errorf(diagnostics.CodeConfigInvalid,
				diagnostics.Span{File: cfg.Dir}, "static_expansion.queries lists unknown query %q", name))
		}
		expandedNames[name] = true
	}
	inputsByTarget := make([][]codegen.QueryInput, len(resolution.Targets))
	for _, cq := range queries {
		frags := codegen.BuildFrags(profile, cq.q)
		in := codegen.QueryInput{
			Q:          cq.q,
			Frags:      frags,
			ParamTypes: cq.paramTypes,
			Columns:    cq.descs[0].Columns,
			Nullable:   cq.nullable,

			NullableParams:   cq.nullableParams,
			Encryption:       cq.encryption,
			PolicyParamTypes: policyParamTypes(drv, cq.woven),
		}
		if expandedNames[cq.q.Name] {
			for _, it := range cq.q.Items {
				if _, hasTree := it.(*template.FilterTree); hasTree {
					res.Diags = append(res.Diags, diagnostics.Errorf(diagnostics.CodeExpansionLarge,
						cq.q.HeaderSpan,
						"%s uses @filter-tree, whose tree space is unbounded; it cannot be statically expanded (its audit surface is the predicate vocabulary and caps)", cq.q.Name))
					break
				}
				if _, hasIn := it.(*template.InExpr); hasIn && drv.expandIn {
					res.Diags = append(res.Diags, diagnostics.Errorf(diagnostics.CodeExpansionLarge,
						cq.q.HeaderSpan,
						"%s uses @in, whose arity space is unbounded on %s; it cannot be statically expanded", cq.q.Name, cfg.Dialect))
					break
				}
			}
			if diagnostics.HasErrors(res.Diags) {
				continue
			}
			shapes, d := expandShapes(cq.q, frags, cfg.Expansion.MaxShapes, drv.style)
			res.Diags = append(res.Diags, d...)
			if shapes != nil {
				in.ExpandedShapes = shapes
				if mode == ModeGenerate {
					// The first write of a run that did not connect.
					shared, err := createOutputDirs(cfg, resolution.Targets)
					if err != nil {
						return nil, err
					}
					if len(shared) > 0 {
						res.Diags = append(res.Diags, shared...)
						return res, nil
					}
					d, err := writeExpandedFiles(cfg, resolution.Targets[cq.target], cq.q.Name, shapes)
					if err != nil {
						return nil, err
					}
					if d != nil {
						res.Diags = append(res.Diags, *d)
					}
				}
			}
		}
		inputsByTarget[cq.target] = append(inputsByTarget[cq.target], in)
	}
	if diagnostics.HasErrors(res.Diags) {
		return res, nil
	}
	generated := make([]map[string][]byte, len(resolution.Targets))
	for ti, t := range resolution.Targets {
		files, diags := codegen.Generate(codegen.Options{
			Package:  t.Package,
			TreeCaps: runtime.TreeCaps{MaxNodes: cfg.TreeCaps.MaxNodes, MaxDepth: cfg.TreeCaps.MaxDepth},
			Style:    drv.style,
			// Codegen-only (design 23): never part of the fingerprint.
			DefaultTimeout: cfg.QueryTimeout.DefaultDuration,
			Explain:        drv.explain,
		}, drv.typemap, inputsByTarget[ti])
		res.Diags = append(res.Diags, diags...)
		generated[ti] = files
	}
	if diagnostics.HasErrors(res.Diags) {
		return res, nil
	}
	if mode == ModeGenerate {
		// The first write of a run that neither connected nor expanded.
		d, err := createOutputDirs(cfg, resolution.Targets)
		if err != nil {
			return nil, err
		}
		if len(d) > 0 {
			res.Diags = append(res.Diags, d...)
			return res, nil
		}
	}
	var stale []diagnostics.Diagnostic
	for ti, t := range resolution.Targets {
		files := generated[ti]
		if mode != ModeGenerate {
			// check writes nothing; it compares the bytes generate
			// would write with the files on disk (design 07 §2.1).
			d, err := staleGenerated(cfg, t, files)
			if err != nil {
				return nil, err
			}
			stale = append(stale, d...)
			continue
		}
		outDir := t.Abs(cfg)
		//maporder:ok one file per element; only which write error is returned depends on the order
		for name, content := range files {
			path := filepath.Join(outDir, name)
			if prev, err := os.ReadFile(path); err == nil && string(prev) == string(content) {
				continue // unchanged: keep mtime for build systems
			}
			if err := cache.WriteFileAtomic(path, content, 0o644); err != nil {
				return nil, err
			}
		}
		if err := removeStaleGenerated(cfg, t, files); err != nil {
			return nil, err
		}
	}
	if diagnostics.HasErrors(res.Diags) {
		return res, nil
	}
	if mode != ModeGenerate {
		// Only a run that produced every target's bytes judges the
		// files on disk: after an error in any target the findings are
		// dropped, the error being what the author has to fix first.
		res.Diags = append(res.Diags, stale...)
		left, err := leftoverPackages(cfg, resolution.Targets, diagnostics.Error)
		if err != nil {
			return nil, err
		}
		res.Diags = append(res.Diags, left...)
		return res, nil
	}
	// The committed tree is now exactly the live set: every entry this
	// run wrote or hit, and nothing else (doc 21 §4).
	live := map[cache.OracleRef]bool{}
	for _, cq := range queries {
		for _, r := range cq.rs {
			live[oracleRef(cq.slug, cq.q.Name, r)] = true
		}
	}
	pruneDiags, err := pruneCache(cfg, live)
	if err != nil {
		return nil, err
	}
	res.Diags = append(res.Diags, pruneDiags...)
	explainDiags, err := writeExplainData(cfg, resolution, queries)
	if err != nil {
		return nil, err
	}
	res.Diags = append(res.Diags, explainDiags...)
	left, err := leftoverPackages(cfg, resolution.Targets, diagnostics.Warning)
	if err != nil {
		return nil, err
	}
	res.Diags = append(res.Diags, left...)
	return res, nil
}

// nativeDDLDiag converts a native catalog-builder refusal into
// SQLETCH215 with a span into the schema file — a user's schema shape
// outside the modeled subset, not an environment failure (the same
// distinction versionPinDiag draws for SQLETCH200).
// sqliteFileAccessDiag converts devdb's refusal of a SQLite schema
// statement that names a database file into SQLETCH322 with a span on
// the statement. The in-process engine would otherwise create or
// overwrite that file wherever the repo-controlled path points — a
// path escape SQLETCH306 cannot see (security audit F15). A statement
// that creates something in the temp schema has the same code.
func sqliteFileAccessDiag(err error) (diagnostics.Diagnostic, bool) {
	fae, ok := errors.AsType[*devdb.SQLiteFileAccessError](err)
	if !ok {
		return diagnostics.Diagnostic{}, false
	}
	span := diagnostics.Span{File: fae.File}
	if fae.Pos >= 0 {
		span.Start, span.End = fae.Pos, fae.Pos+1
	}
	if fae.Temp {
		return diagnostics.Errorf(diagnostics.CodeSQLiteFileAccess, span,
			"%q is created in the temp schema: it would hide a table, view or table function of the same name from every query, the schema snapshot does not show it, and no other connection has it",
			fae.Target).
			WithHint("create it in the main database: drop TEMP/TEMPORARY and the `temp.` prefix, or remove the statement from the schema files"), true
	}
	d := diagnostics.Errorf(diagnostics.CodeSQLiteFileAccess, span,
		"%s is refused in a SQLite schema: the engine runs in-process with filesystem access, so a statement naming a database file would read or write outside the project, bypassing the path-escape policy (SQLETCH306)",
		fae.Action)
	d.Hint = "declare every table in the main database (drop the schema-qualified `x.` prefix) and remove ATTACH/DETACH, VACUUM, and directory PRAGMAs from schema files"
	return d, true
}

func nativeDDLDiag(err error) (diagnostics.Diagnostic, bool) {
	var ue *mysql.UnsupportedDDLError
	if !errors.As(err, &ue) {
		return diagnostics.Diagnostic{}, false
	}
	d := diagnostics.Errorf(diagnostics.CodeNativeDDL,
		diagnostics.Span{File: ue.File, Start: ue.Pos, End: ue.Pos + 1},
		"the native oracle cannot model this schema statement: %s", ue.Msg)
	return d, true
}

func oracleDiag(q *template.QueryTemplate, r ast.Rendering, err error) diagnostics.Diagnostic {
	var ne *dialect.NativeUnsupportedError
	if errors.As(err, &ne) {
		span := q.HeaderSpan
		if ne.Pos >= 0 {
			tOff, _ := r.Map.ToTemplate(ne.Pos)
			span = diagnostics.Span{File: q.HeaderSpan.File, Start: tOff, End: tOff + 1}
		}
		d := diagnostics.Errorf(diagnostics.CodeNativeUnsupported, span,
			"the native oracle refuses %s: outside its modeled subset, and it never guesses", ne.Construct)
		hint := ne.Hint
		if hint == "" {
			hint = "switch to database.oracle: \"server\""
		}
		return d.WithHint("%s", hint)
	}
	if oe, ok := err.(*dialect.OracleError); ok {
		span := q.HeaderSpan
		if oe.Pos >= 0 {
			tOff, _ := r.Map.ToTemplate(oe.Pos)
			span = diagnostics.Span{File: q.HeaderSpan.File, Start: tOff, End: tOff + 1}
		}
		code := diagnostics.CodeOracleFailure
		d := diagnostics.Errorf(code, span, "database rejects this query: %s", oe.Msg)
		if r.About != "" {
			d.Message = "database rejects " + r.About + ": " + oe.Msg
		}
		if oe.Indeterminate {
			d.Code = diagnostics.CodeIndeterminateParam
			d = d.WithHint("pin the parameter's type with an explicit cast, e.g. :param::text")
		}
		return d
	}
	return diagnostics.Errorf(diagnostics.CodeOracleFailure, q.HeaderSpan, "oracle failure: %v", err)
}

// expandShapes precomposes every reachable shape via the SAME runtime
// composer generated code uses, so the expansion is byte-identical to
// what hybrid composition would produce.
func expandShapes(q *template.QueryTemplate, frags []runtime.Frag,
	maxShapes int, style runtime.Style) (map[string]runtime.Expanded, []diagnostics.Diagnostic) {

	keys, truncated := shape.Enumerate(q, maxShapes)
	if truncated {
		return nil, []diagnostics.Diagnostic{diagnostics.Errorf(diagnostics.CodeExpansionLarge,
			q.HeaderSpan,
			"%s reaches more than %d shapes; raise static_expansion.max_shapes or drop the query from static expansion",
			q.Name, maxShapes)}
	}
	out := make(map[string]runtime.Expanded, len(keys))
	for _, k := range keys {
		sqlText, argIdx := runtime.ComposeStyle(style, frags, runtime.ShapeKey{Guards: k.Guards, Choices: k.Choices, Orders: k.Orders})
		out[k.String()] = runtime.Expanded{SQL: sqlText, ArgIdx: argIdx}
	}
	return out, nil
}

// isControlOnlyParam reports a parameter with no bind occurrences —
// pure @when/@choose/@order-by/@filter-tree control, never sent to the
// database.
func isControlOnlyParam(q *template.QueryTemplate, name string) bool {
	p := q.Params[name]
	return p == nil || len(p.Occurrences) == 0
}

func paramSpan(q *template.QueryTemplate, name string) diagnostics.Span {
	if p := q.Params[name]; p != nil && len(p.Occurrences) > 0 {
		return p.Occurrences[0].Span
	}
	return q.HeaderSpan
}

// writeExpandedFiles materializes the audit surface: one .sql file per
// shape under .sqletch/expanded/<target>/<query>/. The target slug is
// part of the path because a query name is unique only within its
// target — without it two packages' same-named queries would overwrite
// each other's audit surface.
//
// The directory is replaced wholesale, so it goes through
// replaceDerivedDir: a symlinked component below the cache parent is
// SQLETCH306 and nothing is deleted or written (never a silent follow).
func writeExpandedFiles(cfg config.Config, t config.ResolvedTarget, query string, shapes map[string]runtime.Expanded) (*diagnostics.Diagnostic, error) {
	rel := filepath.Join("expanded", filepath.FromSlash(t.Slug()), query)
	files := make(map[string][]byte, len(shapes))
	for key, e := range shapes {
		files[shapeFileName(key)+".sql"] = []byte(e.SQL + "\n")
	}
	return replaceDerivedDir(cfg, rel, files)
}

// shapeFileName makes a canonical shape key filename-safe:
// "g=3;c=1,0" -> "g3_c1-0".
func shapeFileName(key string) string {
	r := strings.NewReplacer("=", "", ";", "_", ",", "-")
	return r.Replace(key)
}

// explainData is the per-query summary consumed by `sqletch explain`.
type explainData struct {
	Name       string           `json:"name"`
	Guards     []string         `json:"guards"`
	Chooses    []string         `json:"chooses,omitempty"`
	ShapeCount string           `json:"shape_count"`
	Params     []string         `json:"params"`
	Columns    []string         `json:"columns"`
	Policies   []policyCoverage `json:"policies,omitempty"`
	MaximalSQL string           `json:"maximal_sql"`
}

// policyCoverage is one applied policy in the explain report (§6.3):
// per query, which policies bite and whether each is woven or opted
// out — "which queries are unscoped, and why" as a command's output.
type policyCoverage struct {
	Name      string   `json:"name"`
	Status    string   `json:"status"` // "woven" | "opted_out"
	Reason    string   `json:"reason,omitempty"`
	Conjuncts []string `json:"conjuncts,omitempty"`
}

// policyParamTypes lists, per parameter name, the type that each policy
// woven into a query declares for it. The woven template keeps the first
// declaration only, so codegen needs all of them to refuse policies that
// disagree.
func policyParamTypes(drv driver, woven []policy.WovenPolicy) map[string][]codegen.PolicyParamType {
	out := map[string][]codegen.PolicyParamType{}
	for _, wp := range woven {
		p := wp.Policy
		if wp.OptedOut || p.ParamName == "" || p.ParamType == "" {
			continue
		}
		tr, ok := drv.typeByName(p.ParamType)
		out[p.ParamName] = append(out[p.ParamName], codegen.PolicyParamType{
			Policy: p.Name, SQLType: p.ParamType, Type: tr, Known: ok,
		})
	}
	return out
}

func policyCoverageOf(cq *compiledQuery) []policyCoverage {
	var out []policyCoverage
	for _, wp := range cq.woven {
		pc := policyCoverage{Name: wp.Policy.Name}
		if wp.OptedOut {
			pc.Status = "opted_out"
			pc.Reason = wp.OptOutReason
		} else {
			pc.Status = "woven"
			pc.Conjuncts = wp.Conjuncts
		}
		out = append(out, pc)
	}
	// An opt-out the weaver did not record still exempts the query: the
	// policy applies through a view over one of its tables (design 14
	// §16), which only the catalog-aware enforcement pass can see. That
	// pass has already refused an opt-out naming an inapplicable policy
	// (SQLETCH126), so what is left here is honored.
	for _, o := range cq.q.PolicyOptOuts {
		if !slices.ContainsFunc(out, func(pc policyCoverage) bool { return pc.Name == o.Policy }) {
			out = append(out, policyCoverage{Name: o.Policy, Status: "opted_out", Reason: o.Reason})
		}
	}
	return out
}

func writeExplainData(cfg config.Config, resolution config.Resolution, queries []*compiledQuery) ([]diagnostics.Diagnostic, error) {
	w, err := openExplainWriter(cfg)
	if err != nil {
		return nil, err
	}
	defer w.close()
	drv := driverFor(cfg)
	for _, cq := range queries {
		d := explainData{Name: cq.q.Name, ShapeCount: shape.CountExpand(cq.q, drv.expandIn).String(),
			Policies: policyCoverageOf(cq), MaximalSQL: cq.rs[0].SQL}
		for i, g := range cq.q.GuardAtoms {
			d.Guards = append(d.Guards, fmt.Sprintf("bit %d: %s", i, g.Param))
		}
		for _, it := range cq.q.Items {
			if c, ok := it.(*template.Choose); ok {
				var cases strings.Builder
				for i, cs := range c.Cases {
					if i > 0 {
						cases.WriteString(", ")
					}
					cases.WriteString(cs.Name)
				}
				if c.Default != nil {
					cases.WriteString(", (default)")
				}
				d.Chooses = append(d.Chooses, fmt.Sprintf("%s: %s", c.Param, cases.String()))
			}
		}
		for _, name := range cq.q.ParamOrder {
			tr := cq.paramTypes[name]
			var kinds []string
			if cq.q.Params[name].Optional {
				kinds = append(kinds, "omittable")
			}
			if cq.nullableParams[name] {
				kinds = append(kinds, "nullable")
			}
			if cq.encryption != nil {
				if u, ok := cq.encryption.Params[name]; ok {
					kinds = append(kinds, "encrypted for "+u.Column.Label)
				}
			}
			opt := ""
			if len(kinds) > 0 {
				opt = " (" + strings.Join(kinds, ", ") + ")"
			}
			d.Params = append(d.Params, fmt.Sprintf("%s: %s%s", name, tr.Name, opt))
		}
		for i, col := range cq.descs[0].Columns {
			null := "not null"
			if i < len(cq.nullable) && cq.nullable[i] {
				null = "nullable"
			}
			why := ""
			if i < len(cq.nullReasons) && cq.nullReasons[i] != "" {
				why = "; " + cq.nullReasons[i]
			}
			if cq.encryption != nil {
				if u, ok := cq.encryption.Results[i]; ok {
					why += "; decrypted from " + u.Column.Label
				}
			}
			d.Columns = append(d.Columns, fmt.Sprintf("%s: %s (%s%s)", col.Name, col.Type.Name, null, why))
		}
		data, err := json.MarshalIndent(d, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := w.write(resolution.Targets[cq.target].Slug(), cq.q.Name+".json", append(data, '\n')); err != nil {
			return nil, err
		}
	}
	return w.diags, nil
}

// nameScopeDiags warns when a query name that `overrides` or
// `static_expansion.queries` references exists in more than one target.
// Both key on a NAME, which is unique only within a target since
// design 19, so such an entry silently applies to several queries —
// visible here rather than as a surprise in the generated code.
func nameScopeDiags(cfg config.Config, queryTargets map[string][]string) []diagnostics.Diagnostic {
	referenced := map[string]string{} // name -> which config key names it
	for _, o := range cfg.Overrides {
		if o.Query != "" {
			referenced[o.Query] = "overrides"
		}
	}
	for _, n := range cfg.Expansion.Queries {
		referenced[n] = "static_expansion.queries"
	}
	for _, n := range cfg.Encryption.RawQueries {
		referenced[n] = "encryption.raw_queries"
	}
	names := make([]string, 0, len(referenced))
	for n := range referenced {
		names = append(names, n)
	}
	sort.Strings(names)
	var diags []diagnostics.Diagnostic
	for _, n := range names {
		paths := queryTargets[n]
		if len(paths) < 2 {
			continue
		}
		diags = append(diags, diagnostics.Warnf(diagnostics.CodeTargetNameSpan,
			diagnostics.Span{File: cfg.Path},
			"%s names query %q, which is defined in %d targets (%s): the entry applies to all of them",
			referenced[n], n, len(paths), strings.Join(paths, ", ")).
			WithHint("rename one of the queries if only one was meant"))
	}
	return diags
}

// unknownRawQueries reports the names in encryption.raw_queries that no
// query has: a renamed query would otherwise lose the exemption with an
// error that does not say why, and a query that takes the name later would
// get it.
func unknownRawQueries(cfg config.Config, queryTargets map[string][]string) []diagnostics.Diagnostic {
	var diags []diagnostics.Diagnostic
	for _, name := range cfg.Encryption.RawQueries {
		if _, ok := queryTargets[name]; !ok {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeConfigInvalid,
				diagnostics.Span{File: cfg.Path}, "encryption.raw_queries lists unknown query %q", name))
		}
	}
	return diags
}

// errSharedOutputDir is acquireOracle's signal that two targets share an
// output directory; the SQLETCH315 is already in the run's diagnostics.
var errSharedOutputDir = errors.New("two targets share an output directory")

// createOutputDirs creates the targets' output directories and then reports
// those that are one directory (sharedOutputDirs), which the filesystem
// tells only once they exist. generate calls it before it writes anything.
// Every path was checked to stay inside the project when it was loaded or
// resolved (SQLETCH306).
func createOutputDirs(cfg config.Config, targets []config.ResolvedTarget) ([]diagnostics.Diagnostic, error) {
	for _, t := range targets {
		if err := os.MkdirAll(t.Abs(cfg), 0o755); err != nil {
			return nil, err
		}
	}
	return sharedOutputDirs(cfg, targets), nil
}

// sharedOutputDirs reports every target whose output directory is that of
// an earlier target: each would overwrite and remove the other's files.
// config.ResolveTargets compares the paths; whether two that differ in
// case name one directory is known only to the filesystem, so the
// directories that exist are compared by identity.
func sharedOutputDirs(cfg config.Config, targets []config.ResolvedTarget) []diagnostics.Diagnostic {
	type outputDir struct {
		path string
		info os.FileInfo
	}
	var dirs []outputDir
	var diags []diagnostics.Diagnostic
next:
	for _, t := range targets {
		info, err := os.Stat(t.Abs(cfg))
		if err != nil {
			continue // absent: it holds nothing of another target
		}
		for _, prev := range dirs {
			if os.SameFile(prev.info, info) {
				diags = append(diags, config.OneDirectoryDiag(diagnostics.Span{File: cfg.Path}, prev.path, t.Path))
				continue next
			}
		}
		dirs = append(dirs, outputDir{t.Path, info})
	}
	return diags
}

// removeStaleGenerated deletes the *.gen.go files in a target's output
// directory that this run did not write — a deleted or renamed query
// otherwise leaves a stale method compiled into the package forever.
//
// Only `*.gen.go` is ever removed: every file sqletch emits ends in
// that suffix (pinned by a codegen test), so a hand-written file in the
// same directory is never touched, and neither is a subdirectory. The
// directory is inside the project: an output.path that leaves it is
// refused (SQLETCH306).
func removeStaleGenerated(cfg config.Config, t config.ResolvedTarget, written map[string][]byte) error {
	dir := t.Abs(cfg)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".gen.go") {
			continue
		}
		if _, ok := written[e.Name()]; ok {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// staleGenerated is `check`'s read-only counterpart of generate's write
// loop and removeStaleGenerated: one SQLETCH323 per file in a target's
// output directory that is not what generate leaves there — a file
// whose bytes differ from the ones generate writes, a file generate
// writes that is absent, and a *.gen.go generate removes. `files` is
// codegen.Generate's own result, so the two commands cannot disagree
// about what the output is.
//
// A passing check then means the code that ships is the code that was
// verified: without the comparison, a template, schema or config change
// (a policy added to sqletch.yaml) that was never followed by generate
// left the old code in place under a green check.
func staleGenerated(cfg config.Config, t config.ResolvedTarget, files map[string][]byte) ([]diagnostics.Diagnostic, error) {
	dir := t.Abs(cfg)
	report := func(name, format string) diagnostics.Diagnostic {
		return diagnostics.Errorf(diagnostics.CodeGeneratedStale,
			diagnostics.Span{File: filepath.Join(dir, name)}, format, name).
			WithHint("run `sqletch generate`")
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var diags []diagnostics.Diagnostic
	for _, name := range names {
		prev, err := os.ReadFile(filepath.Join(dir, name))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			diags = append(diags, report(name,
				"generated file %s is missing: `sqletch generate` writes it for the current templates, schema and config"))
		case err != nil:
			return nil, err
		case !bytes.Equal(prev, files[name]):
			diags = append(diags, report(name,
				"generated file %s is out of date: `sqletch generate` writes different content for the current templates, schema and config, so the code on disk is not the code this check verified"))
		}
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return diags, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".gen.go") {
			continue
		}
		if _, ok := files[e.Name()]; ok {
			continue
		}
		diags = append(diags, report(e.Name(),
			"generated file %s is left over: nothing in the current templates and config produces it, and `sqletch generate` removes it"))
	}
	return diags, nil
}

// PrintDiags renders diagnostics in text or JSON to w.
func PrintDiags(w io.Writer, res *Result, jsonFormat bool) {
	diagnostics.Sort(res.Diags)
	// One line index per source file, reused across all of that file's
	// diagnostics: byte offset → (line, col) is then O(log lines) rather
	// than an O(offset) rescan per diagnostic (a file with many
	// diagnostics would otherwise be O(n·d) to render).
	lineMaps := map[string]*diagnostics.LineMap{}
	lineMapFor := func(file string) *diagnostics.LineMap {
		lm, ok := lineMaps[file]
		if !ok {
			lm = diagnostics.NewLineMap(res.Sources[file])
			lineMaps[file] = lm
		}
		return lm
	}
	for _, d := range res.Diags {
		lm := lineMapFor(d.Span.File)
		if jsonFormat {
			line, col := lm.LineCol(d.Span.Start)
			enc, _ := json.Marshal(map[string]any{
				"code": d.Code, "severity": d.Severity.String(),
				"file": d.Span.File, "line": line, "col": col,
				"message": d.Message, "hint": d.Hint,
			})
			fmt.Fprintln(w, string(diagnostics.EscapeJSON(enc)))
			continue
		}
		fmt.Fprintln(w, d.RenderExcerptWith(res.Sources[d.Span.File], lm))
	}
}

// sameCatalog reports whether two snapshots describe the same database
// objects under the same identities, compared as their committed bytes.
func sameCatalog(a, b *cache.Catalog) bool {
	ab, errA := cache.EncodeCatalog(a)
	bb, errB := cache.EncodeCatalog(b)
	return errA == nil && errB == nil && bytes.Equal(ab, bb)
}

// catalogPredatesNullabilityRecord reports whether a committed catalog
// was taken under an older nullability record than the current one
// (cache.NullabilityVersion), on a dialect whose snapshot states it
// (design 04 §3). The schema fingerprint is the same under both, so
// nothing else tells such a catalog from a current one. A catalog
// without the inheritance record of its dialect counts too, whatever
// version it states: the analyzer reads that record (foreign
// descendants, design 05 §2a) and narrows nothing without it.
func catalogPredatesNullabilityRecord(profile dialect.LexerProfile, cat *cache.Catalog) bool {
	return dialect.RecordsNullability(profile) && cat.Nullability < cache.NullabilityVersion ||
		catalogLacksInheritance(profile, cat)
}

// catalogLacksInheritance reports a catalog of a dialect whose tables
// inherit that does not say which do (cache.Catalog.Inheritance).
func catalogLacksInheritance(profile dialect.LexerProfile, cat *cache.Catalog) bool {
	return dialect.TablesInherit(profile) && !cat.RecordsInherits()
}

// staleCatalogDiag is SQLETCH207: the committed catalog was written
// under an older nullability record (catalogPredatesNullabilityRecord).
// Plain check and the language server report it, at the catalog file,
// instead of connecting: the generated code on disk was written from
// that catalog and can hold a non-nullable field the current rules make
// nullable, and a comparison of generated bytes computed from the same
// catalog cannot see it. generate takes the snapshot again.
func staleCatalogDiag(cfg config.Config, profile dialect.LexerProfile, cat *cache.Catalog) (diagnostics.Diagnostic, bool) {
	if !catalogPredatesNullabilityRecord(profile, cat) {
		return diagnostics.Diagnostic{}, false
	}
	file := filepath.Join(cfg.Abs(cfg.Cache.Path), cache.CatalogFile)
	why := fmt.Sprintf("nullability record version %d, this sqletch reads the schema under version %d", cat.Nullability, cache.NullabilityVersion)
	if cat.Nullability >= cache.NullabilityVersion {
		why = "it has no inheritance record, which says which tables return the rows of other tables"
	}
	d := diagnostics.Errorf(diagnostics.CodeCatalogStale, diagnostics.Span{File: file},
		"the committed catalog %s was written under older nullability rules (%s): a column it calls NOT NULL can be nullable under the current rules, and the generated code written from it can hold a non-nullable field for such a column",
		cacheFilePath(cfg, cache.CatalogFile), why)
	d.Hint = "run `sqletch generate`: it connects to the dev database once, takes the schema snapshot again and rewrites the cache and the generated code; commit the result"
	return d, true
}

// catalogPredatesPolicyRecords reports whether a committed catalog lacks
// a record the policy checks read (design 14 §16, §17), or has it under
// older rules of the dialect: what its views read, or its relations and
// which of them return rows of another. Such a catalog was written by an
// older release. This function speaks for the policy checks alone: the
// nullability analyzer reads the inheritance record too (foreign
// descendants, design 05 §2a), with or without policies, and
// catalogPredatesNullabilityRecord covers that.
func catalogPredatesPolicyRecords(profile dialect.LexerProfile, needed bool, cat *cache.Catalog) bool {
	if !needed {
		return false
	}
	if cat.Inheritance < dialect.RelationsVersion(profile) {
		return true
	}
	if !cat.HasViewReads(dialect.ViewReadsVersion(profile)) {
		for i := range cat.Tables {
			if cat.Tables[i].IsView {
				return true
			}
		}
	}
	return false
}
