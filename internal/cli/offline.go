package cli

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/encryption"
	"github.com/moznion/go-sqletch/internal/lint"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/rules"
	"github.com/moznion/go-sqletch/internal/template"
)

// OfflineChecker is the LSP-facing slice of the pipeline
// (docs/design/10-lsp.md §4): scan + lexical + R1 per file, memoized
// by content hash; duplicate-name detection across the workspace; and
// the catalog-dependent pass for exactly those queries whose catalog
// and renderings are all present in the committed cache. It NEVER
// opens a database connection.
type OfflineChecker struct {
	cfg  config.Config
	drv  driver
	memo map[string]*fileMemo
	// pols are the compiled policies (empty when the config declares
	// none or the set failed validation); polDiags carry the one-time
	// SQLETCH303s, surfaced against the config path on every Check.
	// Weaving is offline by construction (§4.1: render + parse, no
	// catalog), so the LSP runs it too.
	pols     []policy.Policy
	polDiags []diagnostics.Diagnostic

	// catMemo caches the loaded catalog across Checks so a keystroke
	// does not re-glob, re-read, and re-hash every schema file (and
	// re-parse the catalog JSON) when nothing changed. It is validated
	// by a cheap stat signature of the schema files plus the catalog
	// file, so a schema edit or a `generate` run (which rewrites the
	// catalog) refreshes it; the per-query oracle Descs are still read
	// fresh every Check, so a cold→warm cache transition is picked up
	// with no stale-diagnostic risk.
	catMemo *catalogMemo
	// schemaReads counts full schema-file reads (test seam for the
	// memo: an unchanged Check must not read schema files again).
	schemaReads int

	// tgtMemo caches the target resolution across Checks. Resolving
	// walks the filesystem — with a `**` pattern, a whole subtree — and
	// a keystroke must not pay for that. The memo is validated by the
	// stat signature of every directory the walk CONSULTED plus the
	// config file: a directory's mtime moves when an entry is added or
	// removed, so a new (or deleted) template file invalidates it
	// without re-walking. targetWalks counts real resolutions (test
	// seam, like schemaReads).
	tgtMemo     *targetMemo
	targetWalks int
}

// fileOwner is the target a workspace file belongs to, in the two
// spellings the check needs: Path scopes duplicate-name detection, Slug
// addresses the committed cache.
type fileOwner struct{ path, slug string }

type targetMemo struct {
	dirs   []schemaStat // reused shape: path + stat signature
	cfgSig statSig
	res    config.Resolution
	diags  []diagnostics.Diagnostic
}

// resolveTargets returns the workspace's target resolution, reusing
// the previous one while every directory it depended on is unchanged.
func (c *OfflineChecker) resolveTargets() (config.Resolution, []diagnostics.Diagnostic) {
	cfgSig := statOf(c.cfg.Path)
	if m := c.tgtMemo; m != nil && m.cfgSig == cfgSig && sameSchemaStat(m.dirs, statSchema(dirPaths(m.dirs))) {
		return m.res, m.diags
	}
	c.targetWalks++
	res, diags := c.cfg.ResolveTargets()
	c.tgtMemo = &targetMemo{dirs: statSchema(res.Dirs), cfgSig: cfgSig, res: res, diags: diags}
	return res, diags
}

func dirPaths(ss []schemaStat) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = s.path
	}
	return out
}

// statSig is a file's cheap change signature: size + mod time, or
// absent. Used only for in-process memo invalidation, never emitted.
type statSig struct {
	size   int64
	modNs  int64
	exists bool
}

func statOf(path string) statSig {
	fi, err := os.Stat(path)
	if err != nil {
		return statSig{}
	}
	return statSig{size: fi.Size(), modNs: fi.ModTime().UnixNano(), exists: true}
}

// resolvedID is a file's symlink-resolved identity, used ONLY to dedupe
// the same file reached under different spellings (a symlinked
// workspace path vs its resolved twin). A path that does not resolve (a
// new unsaved buffer, a broken symlink) keys on its cleaned form. This
// value is never stored or published: paths keep their original
// spelling so a published diagnostic URI matches the one the editor
// opened.
func resolvedID(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// absClean absolutizes p against the process working directory. The LSP
// receives open-buffer paths as absolute file:// URIs, while config globs
// expand relative to a relative cfg.Dir (the shipped default is
// `--config sqletch.yaml`, cwd = workspace root). Comparing the two on a
// common absolute footing is what lets resolvedID dedupe a file reached
// both ways; keying WorkspaceCheck (and thus every published diagnostic
// URI) on the absolute path is also what keeps a config/policy diagnostic
// from publishing to an invalid authority-bearing URI like
// file://sqletch.yaml. A path that cannot be absolutized keeps its
// cleaned form.
func absClean(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return filepath.Clean(p)
}

type schemaStat struct {
	path string
	sig  statSig
}

type catalogMemo struct {
	schema  []schemaStat
	catPath string
	catSig  statSig
	cat     *cache.Catalog
	// rel is what the policy check reads of cat. It lives exactly as
	// long as cat does, so a Check of an unchanged snapshot computes
	// nothing again and a replaced snapshot never meets the old value.
	rel *policy.CatalogRelations
	// enc is the `encryption` block resolved against cat, and encDiags
	// what is wrong with it.
	enc      *encryption.Set
	encDiags []diagnostics.Diagnostic
	store    *cache.Store
	fp       string
	ok       bool
}

func statSchema(paths []string) []schemaStat {
	out := make([]schemaStat, len(paths))
	for i, p := range paths {
		out[i] = schemaStat{path: p, sig: statOf(p)}
	}
	return out
}

func sameSchemaStat(a, b []schemaStat) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type fileMemo struct {
	hash  [sha256.Size]byte
	file  *template.QueryFile
	diags []diagnostics.Diagnostic
	// rends holds per-query renderings for the cache lookup of the
	// catalog-dependent pass; nil when the file has scan errors.
	// Renderings are of the WOVEN templates in wovenq.
	rends map[string][]ast.Rendering
	// wovenq maps query name -> woven template; the catalog-dependent
	// pass must consume it, never the scanned original.
	wovenq map[string]*template.QueryTemplate
	// queried holds the "may" keys of the relations the file's
	// renderings name (queriedRelations), computed when the SQLETCH136
	// judgement first asks; nil while it has not, or when a query of
	// the file has no renderings.
	queried map[string]bool
}

// WorkspaceCheck is one consistent snapshot of the workspace's
// diagnostics, keyed by absolute template path.
type WorkspaceCheck struct {
	Diags   map[string][]diagnostics.Diagnostic
	Files   map[string]*template.QueryFile
	Sources map[string][]byte
}

func NewOfflineChecker(cfg config.Config) *OfflineChecker {
	c := &OfflineChecker{cfg: cfg, drv: driverFor(cfg), memo: map[string]*fileMemo{}}
	c.pols, c.polDiags = compilePolicies(c.drv, cfg)
	return c
}

// Check analyzes the workspace with overlay contents (open editor
// buffers) replacing disk. It degrades rather than failing: an
// unreadable glob-matched file becomes a per-file diagnostic
// (CodeSourceUnreadable) and the rest of the workspace still checks, so
// the error return is retained only for the interface and is currently
// always nil. User mistakes are diagnostics.
func (c *OfflineChecker) Check(overlay map[string][]byte) (WorkspaceCheck, error) {
	res := WorkspaceCheck{
		Diags:   map[string][]diagnostics.Diagnostic{},
		Files:   map[string]*template.QueryFile{},
		Sources: map[string][]byte{},
	}

	// Rebuild the overlay under cleaned keys (the LSP already cleans via
	// uriToPath; a direct caller may not) so a content lookup at read
	// time uses the same key. Cleaning preserves the caller's spelling —
	// only symlink IDENTITY (resolvedID below) is used to dedupe, never
	// to rewrite a path, so a published diagnostic keeps the URI the
	// editor opened.
	if len(overlay) > 0 {
		canon := make(map[string][]byte, len(overlay))
		for p, src := range overlay {
			canon[absClean(p)] = src
		}
		overlay = canon
	}

	// File set: open overlay buffers first (an edited buffer wins over
	// its on-disk glob twin), then config globs. A file reached BOTH ways
	// — e.g. the editor opened it under a symlinked workspace path (/tmp)
	// while the glob expands the resolved path (/private/tmp) — must
	// enter ONCE, else every query is flagged a duplicate and checked
	// against the stale disk copy. Dedupe keys on symlink-resolved
	// identity but each path keeps its own spelling for reading and
	// publishing. A glob error (typoed pattern, or no template files yet
	// in a fresh project) must not take the server down — the open
	// buffers still get checked.
	seen := map[string]bool{} // resolved identity → already added
	var paths []string
	add := func(p string) {
		id := resolvedID(p)
		if seen[id] {
			return
		}
		seen[id] = true
		paths = append(paths, p)
	}
	overlayPaths := make([]string, 0, len(overlay))
	for p := range overlay {
		overlayPaths = append(overlayPaths, p)
	}
	sort.Strings(overlayPaths) // deterministic add() precedence
	for _, p := range overlayPaths {
		add(p)
	}
	resolution, targetDiags := c.resolveTargets()
	// Which target owns a file decides the SCOPE of duplicate-name
	// detection below: two generated packages may each define GetUser.
	// The owner carries both spellings a file needs: the output path
	// (the duplicate-name scope) and the slug the committed cache names
	// entries with (doc 21 §3) — the LSP must look where the pipeline
	// writes. Slug() is per target, never per file: this runs on every
	// keystroke.
	fileTarget := map[string]fileOwner{}
	for _, t := range resolution.Targets {
		owner := fileOwner{path: t.Path, slug: t.Slug()}
		for _, f := range t.Files {
			p := absClean(f)
			fileTarget[p] = owner
			add(p)
		}
	}
	sort.Strings(paths)

	// Per-file phase, memoized by content hash. One unreadable
	// glob-matched file (permission denied, a broken symlink) must not
	// abort the whole snapshot: that would freeze EVERY file's
	// diagnostics for the rest of the session. Report it against that
	// file and keep checking the rest; only the readable files advance to
	// the workspace and catalog phases below (which index res.Files /
	// c.memo per path and would nil-panic on a skipped one).
	readable := make([]string, 0, len(paths))
	for _, p := range paths {
		src, ok := overlay[p]
		if !ok {
			var err error
			src, err = os.ReadFile(p)
			if err != nil {
				res.Diags[p] = append(res.Diags[p], diagnostics.Errorf(
					diagnostics.CodeSourceUnreadable, diagnostics.Span{File: p},
					"cannot read template file: %v", err))
				continue
			}
		}
		m := c.analyzeFile(p, src)
		res.Sources[p] = src
		res.Files[p] = m.file
		res.Diags[p] = append([]diagnostics.Diagnostic(nil), m.diags...)
		readable = append(readable, p)
	}
	paths = readable

	// Broken policies degrade to unwoven checking (never a crash),
	// with the SQLETCH303s pinned to the config file on every snapshot.
	if len(c.polDiags) > 0 {
		// Absolute key so the config diagnostic publishes to a valid
		// file:///abs URI (a relative cfg.Path would yield the invalid
		// authority-bearing file://sqletch.yaml).
		cfgKey := absClean(c.cfg.Path)
		res.Diags[cfgKey] = append(res.Diags[cfgKey], c.polDiags...)
	}

	// Resolution diagnostics (a malformed target, an escaping pattern,
	// a pattern matching nothing) belong to the config file, and are
	// republished on every snapshot like the policy ones.
	if len(targetDiags) > 0 {
		cfgKey := absClean(c.cfg.Path)
		res.Diags[cfgKey] = append(res.Diags[cfgKey], targetDiags...)
	}

	// Workspace phase: duplicate query names, first definition in
	// sorted-path order wins — the same collation the pipeline gets
	// from the resolution, so CLI and LSP flag the same file. The scope
	// is the TARGET, not the workspace: two generated packages may each
	// define GetUser. A buffer that belongs to no target is its own
	// scope (it generates nothing, but its queries are still checked).
	names := map[string]map[string]string{}
	dup := map[*template.QueryTemplate]bool{}
	for _, p := range paths {
		scope := fileTarget[p].path
		byName := names[scope]
		if byName == nil {
			byName = map[string]string{}
			names[scope] = byName
		}
		for _, q := range res.Files[p].Queries {
			if prev, isDup := byName[q.Name]; isDup {
				dup[q] = true
				res.Diags[p] = append(res.Diags[p], diagnostics.Errorf(diagnostics.CodeDuplicateQueryName,
					q.HeaderSpan, "query %q already defined in %s", q.Name, prev))
				continue
			}
			byName[q.Name] = p
			res.Diags[p] = append(res.Diags[p], nullOverrideConflictDiags(c.cfg, q)...)
		}
	}

	// Catalog-dependent phase, cache hits only. A file that already
	// has errors is skipped (the pipeline stops there too); a query
	// with any rendering missing from the cache is skipped entirely —
	// partial oracle data must not produce half-true agreement
	// diagnostics.
	if rel, store, fp, ok := c.loadCatalog(); ok {
		// The policy set against the snapshot and every query of the
		// workspace (SQLETCH136): like the other config findings,
		// republished at the config file on every Check. The queries are
		// read only when the snapshot lacks a designated name, and each
		// file's names are kept with its memo.
		queried := func() map[string]bool {
			keys := map[string]bool{}
			for _, p := range paths {
				fk := c.fileQueried(c.memo[p])
				if fk == nil {
					return nil
				}
				maps.Copy(keys, fk)
			}
			return keys
		}
		d := policy.UnknownDesignations(c.pols, rel, queried, c.cfg.Path)
		d = append(d, policy.ShadowedTableFunctions(c.drv.profile, c.drv.frontend, c.pols, rel, c.cfg.Path)...)
		d = append(d, c.catMemo.encDiags...)
		if len(d) > 0 {
			cfgKey := absClean(c.cfg.Path)
			res.Diags[cfgKey] = append(res.Diags[cfgKey], d...)
		}
		// A catalog written under older nullability rules is reported
		// once, at the catalog file; the editor never connects.
		if d, old := staleCatalogDiag(c.cfg, c.drv.profile, c.catMemo.cat); old {
			res.Diags[d.Span.File] = append(res.Diags[d.Span.File], d)
		}
		for _, p := range paths {
			m := c.memo[p]
			if m.rends == nil || diagnostics.HasErrors(res.Diags[p]) {
				continue
			}
			for _, q := range m.file.Queries {
				if dup[q] {
					continue
				}
				rs := m.rends[q.Name]
				if rs == nil {
					continue
				}
				wq := m.wovenq[q.Name]
				if wq == nil {
					wq = q
				}
				descs, hit := loadDescs(c.drv, store, rel.Catalog(), fp, fileTarget[p].slug, q.Name, rs)
				if !hit {
					continue
				}
				_, d, err := resolvedChecks(c.drv, c.cfg.Dialect, c.pols, wq, rs, descs, rel, c.catMemo.enc, c.cfg.Lint)
				if err != nil {
					continue // internal re-parse failure; the CLI will surface it
				}
				res.Diags[p] = append(res.Diags[p], d...)
			}
		}
	}

	for p := range res.Diags {
		diagnostics.Sort(res.Diags[p])
	}
	return res, nil
}

// fileQueried returns the "may" keys of the relations the file's
// queries name, or nil when they cannot all be seen: the file has scan
// errors, or one of its queries has no renderings.
func (c *OfflineChecker) fileQueried(m *fileMemo) map[string]bool {
	if m == nil || m.rends == nil {
		return nil
	}
	if m.queried != nil {
		return m.queried
	}
	keys := map[string]bool{}
	for _, q := range m.file.Queries {
		rs := m.rends[q.Name]
		if rs == nil || !queriedRelations(c.drv, rs, keys) {
			return nil
		}
	}
	m.queried = keys
	return keys
}

// queriedRelations adds to keys the "may" key of every relation the
// renderings of one query name (policy.AddQueriedRelations), for the
// SQLETCH136 judgement of pipeline.Run and the OfflineChecker. The
// verification renderings hold every fragment of the template, so no
// shape names a relation they do not. It reports false when a rendering
// does not parse: the query's relations are then not known.
func queriedRelations(drv driver, rs []ast.Rendering, keys map[string]bool) bool {
	for _, r := range rs {
		tree, err := drv.frontend.Parse(r.SQL)
		if err != nil {
			return false
		}
		policy.AddQueriedRelations(keys, drv.profile, tree)
	}
	return true
}

// maxMemoEntries caps the per-file memo. It is keyed by path and never
// evicted, and the LSP feeds it overlay paths straight from client
// didOpen notifications — a hostile or buggy client streaming
// ever-distinct URIs would otherwise grow it without bound. The cap is
// far above any real workspace's template-file count; a workspace
// legitimately over it just loses memoization once per overflow.
const maxMemoEntries = 16384

// analyzeFile runs the per-file offline phase (scan, lexical, R1) and
// memoizes it by content hash.
func (c *OfflineChecker) analyzeFile(path string, src []byte) *fileMemo {
	h := sha256.Sum256(src)
	if m, ok := c.memo[path]; ok && m.hash == h {
		return m
	}
	// The memo is a pure cache validated by content hash on read, so
	// wholesale clearing is always safe — the next Check re-analyzes and
	// repopulates, just slower for one snapshot. Only a NEW path can
	// grow the map (an existing entry is replaced in place below).
	if _, ok := c.memo[path]; !ok && len(c.memo) >= maxMemoEntries {
		c.memo = map[string]*fileMemo{}
	}
	m := &fileMemo{hash: h}
	file, diags := scanSource(template.NewScanner(c.drv.profile), path, src)
	m.file = file
	m.diags = diags
	// Rendering a template whose scan already failed risks probing
	// malformed fragments for no user benefit; the scan diagnostics
	// are the actionable ones.
	if !diagnostics.HasErrors(diags) {
		m.rends = map[string][]ast.Rendering{}
		m.wovenq = map[string]*template.QueryTemplate{}
		for _, q := range file.Queries {
			wres, rs, d, err := scanChecks(c.drv, c.pols, q, c.cfg.Verification.MaxShapes, c.cfg.Lint)
			m.diags = append(m.diags, d...)
			if err != nil {
				m.diags = append(m.diags, diagnostics.Errorf(diagnostics.CodeRenderingParse,
					q.HeaderSpan, "internal: rendering failed: %v", err))
				continue
			}
			m.rends[q.Name] = rs
			m.wovenq[q.Name] = wres.Query
		}
	}
	c.memo[path] = m
	return m
}

// loadCatalog recomputes the schema fingerprint from disk and loads
// the committed catalog; any gap (unreadable schema, cold cache)
// reports !ok and the caller degrades to the offline-only checks.
func (c *OfflineChecker) loadCatalog() (*policy.CatalogRelations, *cache.Store, string, bool) {
	schemaPaths, err := c.cfg.ExpandGlobs(c.cfg.Schema.Files)
	if err != nil {
		return nil, nil, "", false
	}
	schema := statSchema(schemaPaths)
	// Fast path: schema files unchanged AND the catalog file's presence
	// and content are unchanged (a `generate` run rewrites it, and a
	// cold→warm transition makes it appear). Neither reads any schema
	// file nor re-parses the catalog JSON.
	if m := c.catMemo; m != nil && sameSchemaStat(m.schema, schema) && statOf(m.catPath) == m.catSig {
		if !m.ok {
			return nil, nil, "", false
		}
		return m.rel, m.store, m.fp, true
	}

	c.schemaReads += len(schemaPaths)
	var schemaFiles []cache.SchemaFile
	for _, p := range schemaPaths {
		content, err := os.ReadFile(p)
		if err != nil {
			return nil, nil, "", false
		}
		rel, _ := filepath.Rel(c.cfg.Dir, p)
		schemaFiles = append(schemaFiles, cache.SchemaFile{Path: rel, Content: content})
	}
	fp := cache.Fingerprint(c.cfg.Dialect, c.cfg.ServerVersion, schemaFiles)
	cacheDir := c.cfg.Abs(c.cfg.Cache.Path)
	store := cache.NewStore(cacheDir)
	catPath := filepath.Join(cacheDir, cache.CatalogFile)
	cat, ok := store.LoadCatalog(fp)
	// Record the memo AFTER the load so catSig reflects the file we just
	// read (present or absent); a later appearance/rewrite invalidates.
	c.catMemo = &catalogMemo{
		schema:  schema,
		catPath: catPath,
		catSig:  statOf(catPath),
		cat:     cat,
		rel:     policy.NewCatalogRelations(c.drv.profile, cat),
		store:   store,
		fp:      fp,
		ok:      ok,
	}
	if !ok {
		return nil, nil, "", false
	}
	c.catMemo.enc, c.catMemo.encDiags = compileEncryption(c.drv, c.cfg, cat)
	return c.catMemo.rel, store, fp, true
}

// loadDescs resolves every rendering through the committed oracle
// cache; a single miss fails the whole query (all-or-nothing).
func loadDescs(drv driver, store *cache.Store, cat *cache.Catalog, fp, slug, query string, rs []ast.Rendering) ([]dialect.Desc, bool) {
	descs := make([]dialect.Desc, len(rs))
	for i, r := range rs {
		e, ok := loadOracleEntry(drv, store, cat, oracleRef(slug, query, r), fp, r.SQL)
		if !ok {
			return nil, false
		}
		descs[i] = dialect.DescFromEntry(e)
	}
	return descs, true
}

// appendOtherBodies adds R3's and R2's findings in the @choose cases and
// @default bodies that the maximal rendering does not hold. Each is in
// one other rendering, which is checked whole, so what it shares with the
// maximal one is found again and dropped. The other rules of
// CheckResolved do not ask for a guard: the oracle has accepted the
// rendering with every guard on, and that answers them.
func appendOtherBodies(diags []diagnostics.Diagnostic, drv driver, q *template.QueryTemplate, rs []ast.Rendering,
	cat *cache.Catalog) ([]diagnostics.Diagnostic, error) {

	for _, r := range rs[1:] {
		if r.Kind != ast.RenderCase && r.Kind != ast.RenderOrderDefault {
			continue
		}
		tree, err := drv.frontend.Parse(r.SQL)
		if err != nil {
			return nil, fmt.Errorf("internal: rendering re-parse: %w", err)
		}
		for _, d := range rules.CheckResolved(drv.profile, q, r, tree, cat) {
			if (d.Code == diagnostics.CodeScopeViolation || d.Code == diagnostics.CodeStarExpansion) && !slices.Contains(diags, d) {
				diags = append(diags, d)
			}
		}
	}
	return diags, nil
}

// resolved is what resolvedChecks finds out for code generation.
type resolved struct {
	paramTypes map[string]dialect.TypeRef
	encryption *encryption.Plan // nil when the query has no encrypted value
}

// resolvedChecks is the catalog-dependent pass shared by pipeline.Run
// and the OfflineChecker: R3/R2/planner-sensitivity (CheckResolved),
// policy enforcement (SQLETCH124/126 — so violations appear live in
// the editor), Tier 1 type agreement and parameter resolution,
// `-- @param` hint validation, and Tier 2 missing-annotation
// enforcement. Offline once the descs are in hand. q must be the
// WOVEN template. rel carries the catalog: a caller builds it once per
// snapshot (policy.NewCatalogRelations) and passes it for every query,
// so no query is judged with another snapshot's relations.
func resolvedChecks(drv driver, dialectName string, pols []policy.Policy, q *template.QueryTemplate, rs []ast.Rendering,
	descs []dialect.Desc, rel *policy.CatalogRelations, enc *encryption.Set, lintOn bool) (resolved, []diagnostics.Diagnostic, error) {

	cat := rel.Catalog()
	tree, err := drv.frontend.Parse(rs[0].SQL)
	if err != nil {
		return resolved{}, nil, fmt.Errorf("internal: maximal rendering re-parse: %w", err)
	}
	var diags []diagnostics.Diagnostic
	diags = append(diags, rules.CheckResolved(drv.profile, q, rs[0], tree, cat)...)
	if diags, err = appendOtherBodies(diags, drv, q, rs, cat); err != nil {
		return resolved{}, nil, err
	}
	diags = append(diags, policy.EnforceWithRelations(drv.profile, drv.frontend, pols, q, tree, rs[0], rel)...)
	diags = append(diags, directiveHygieneDiags(q, descs[0])...)
	paramTypes := map[string]dialect.TypeRef{}
	if !drv.annotationsRequired {
		// Tier 1: the oracle types parameters; agreement is checked
		// across renderings, the findings of ResolveParamTypes included.
		diags = append(diags, rules.CheckTypeAgreement(q, rs, descs)...)
		types, _ := rules.ResolveParamTypes(q, rs, descs)
		for _, pt := range types {
			paramTypes[pt.Name] = pt.Type
		}
	}
	// `-- @param` hints supply the parameter types on Tier 2, and on
	// Tier 1 assert the oracle's. Sorted: diagnostics may not depend on
	// map iteration order.
	hintedParams := make([]string, 0, len(q.TypeHints))
	for name := range q.TypeHints {
		hintedParams = append(hintedParams, name)
	}
	sort.Strings(hintedParams)
	for _, name := range hintedParams {
		hint := q.TypeHints[name]
		if _, known := q.Params[name]; !known {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeUnsupportedType,
				hint.Span, "@param hint for unknown parameter %q", name))
			continue
		}
		tr, ok := drv.typeByName(hint.SQLType)
		if !ok {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeUnsupportedType,
				hint.Span, "unknown SQL type %q in @param hint", hint.SQLType))
			continue
		}
		// Tier 1: the oracle already typed this parameter against the
		// real server. An annotation that disagrees would bind at a type
		// the query was never verified with, breaking premise P1 — and
		// the mismatch is invisible to every other phase, because the
		// oracle types the rendering and never sees the annotation.
		if inferred, ok := paramTypes[name]; ok && inferred.OID != tr.OID {
			d := diagnostics.Errorf(diagnostics.CodeParamHintConflict, hint.Span,
				"`-- @param %s: %s` types the parameter as %s, but the oracle infers %s from the query; binding at an unverified type would break the compile-time type guarantee",
				name, hint.SQLType, tr.Name, inferred.Name)
			d.Hint = fmt.Sprintf("remove the annotation (%s infers parameter types)", dialectName)
			if drv.writableName != nil {
				if spelling, ok := drv.writableName(inferred.OID); ok {
					d.Hint += fmt.Sprintf(", or correct it to `-- @param %s: %s`", name, spelling)
				}
			}
			diags = append(diags, d)
			continue // the verified type wins; a rejected hint never reaches codegen
		}
		paramTypes[name] = tr
	}
	if drv.annotationsRequired {
		// Tier 2: the protocol does not type parameters; every
		// non-control parameter needs its annotation.
		for _, name := range q.ParamOrder {
			if _, ok := paramTypes[name]; ok {
				continue
			}
			if isControlOnlyParam(q, name) {
				continue
			}
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeUnsupportedType,
				paramSpan(q, name),
				"parameter %q needs a `-- @param %s: <type>` annotation (the %s protocol does not type parameters)",
				name, name, dialectName))
		}
	}
	// @when literal agreement, on the FINAL parameter types (oracle or
	// annotation): the one rule of every dialect, decided from the Go
	// type code generation gives the parameter.
	diags = append(diags, rules.CheckWhenLiterals(q, drv.typemap, paramTypes, drv.expandIn)...)
	if drv.columnHintsRequired {
		// SQLite: expression columns have no declared type; fill them
		// from `-- @column` annotations, in every rendering's Desc
		// (the cache stores the raw oracle answer).
		known := map[string]bool{}
		for di := range descs {
			for ci := range descs[di].Columns {
				col := &descs[di].Columns[ci]
				known[col.Name] = true
				if col.Type.OID != 0 {
					continue
				}
				hint, ok := q.ColumnHints[col.Name]
				if !ok {
					if di == 0 { // one diagnostic per column, not per rendering
						diags = append(diags, diagnostics.Errorf(diagnostics.CodeUnsupportedType,
							q.HeaderSpan,
							"result column %q is an expression with no declared type on %s; add `-- @column %s: <type>`",
							col.Name, dialectName, col.Name))
					}
					continue
				}
				tr, ok := drv.typeByName(hint.SQLType)
				if !ok {
					if di == 0 {
						diags = append(diags, diagnostics.Errorf(diagnostics.CodeUnsupportedType,
							hint.Span, "unknown SQL type %q in @column hint", hint.SQLType))
					}
					continue
				}
				col.Type = tr
			}
		}
		var hintNames []string
		for name := range q.ColumnHints {
			if !known[name] {
				hintNames = append(hintNames, name)
			}
		}
		sort.Strings(hintNames)
		for _, name := range hintNames {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeUnsupportedType,
				q.ColumnHints[name].Span, "@column hint for unknown result column %q", name))
		}
	}
	// `-- @column` hints ASSERT against any column type the oracle
	// supplied (SQLETCH216, the SQLETCH213 rule applied to columns):
	// under the native backend hints SUPPLY expression types, so
	// whenever an oracle answer exists to check them against — a
	// server-backed run, or a catalog-typed direct column — a wrong
	// hint must be loud, never silently overridden. Sorted, and the
	// oracle wins.
	colHintNames := make([]string, 0, len(q.ColumnHints))
	for name := range q.ColumnHints {
		colHintNames = append(colHintNames, name)
	}
	sort.Strings(colHintNames)
	for _, name := range colHintNames {
		hint := q.ColumnHints[name]
		tr, ok := drv.typeByName(hint.SQLType)
		if !ok {
			continue // reported above where hints are load-bearing
		}
		for _, col := range descs[0].Columns {
			if col.Name != name || col.Type.OID == 0 || col.Type.OID == tr.OID {
				continue
			}
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeColumnHintConflict,
				hint.Span,
				"@column says %q is %s, but the oracle typed it %s — the oracle wins; fix or drop the annotation",
				name, hint.SQLType, col.Type.Name))
			break
		}
	}
	// Column encryption (design 28) judges the statement as it runs, so it
	// reads the woven renderings and the final parameter types.
	plan, encDiags, err := enc.Check(q, rs, descs, paramTypes)
	if err != nil {
		return resolved{}, nil, err
	}
	diags = append(diags, encDiags...)
	// SQLETCHL005 (design 24): needs column types and the final
	// parameter types, so it runs last, in this shared pass.
	if lintOn {
		diags = append(diags, lint.CheckTypes(drv.profile, dialectName, q, rs, tree, cat, paramTypes, drv.typeByName)...)
	}
	return resolved{paramTypes: paramTypes, encryption: plan}, diags, nil
}
