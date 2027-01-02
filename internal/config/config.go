// Package config loads and validates sqletch.yaml. Strict decoding:
// unknown keys are errors, required fields are named in messages.
// See docs/design/07-cli-config.md.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/lexer"
	"github.com/goccy/go-yaml/parser"
	"github.com/goccy/go-yaml/token"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// maxConfigBytes bounds the sqletch.yaml a run will read. A config file is
// authored by hand and never legitimately large: the three shipped example
// configs are each well under 1 KiB, and even a synthetic 1000-query,
// 200-override, 20-policy config is only ~20 KiB — so a 256 KiB cap clears
// every plausible legitimate config by more than a 10x margin (a config would
// need thousands of top-level entries to approach it). The cap is deliberately
// TIGHT as defense-in-depth: config/templates are trusted first-party
// artifacts, so this is not a vulnerability fix, but a tight byte bound is a
// cheap one-time backstop against unknown goccy lexer/parser pathologies on a
// clone-and-run, `sqletch lsp` workspace-open, or CI-on-untrusted-fork edge,
// and it forecloses an attacker-planted giant file OOMing the process.
const maxConfigBytes = 256 << 10 // 256 KiB

// maxExpandedNodes bounds the node count a YAML document may expand to
// once anchors/aliases are resolved. YAML alias fan-out is exponential
// ("billion laughs"): a ~600-byte file can name ~1e9 nodes and hang the
// decoder for tens of seconds, and DisallowUnknownField does NOT
// short-circuit amplification aimed at a KNOWN typed field
// (static_expansion.queries). The cap is far above any realistic flat
// config (bounded by maxConfigBytes to well under 1e6 nodes) yet
// rejects a bomb after O(input) work, before any expansion happens.
const maxExpandedNodes = 1 << 20

// maxNestingDepth bounds the structural nesting depth a YAML document may
// reach — BOTH flow-collection nesting (open `[`/`{` tokens) and compact
// single-line block-context nesting (a run of block indicators `- `/`? ` at
// strictly increasing columns). This is a SECOND, independent DoS vector
// from alias fan-out: goccy/go-yaml's parser is superlinear (≈O(n^2)) in
// MEMORY in nesting depth alone, with no aliases involved. A deeply nested
// document sized well UNDER maxConfigBytes drives the parser (or, once the
// parse fails, the error formatter) to gigabytes and OOM-kills the process —
// and the alias guard cannot help, because boundYAMLExpansion must itself
// call parser.ParseBytes first, so the parse IS the blow-up. The depth is
// therefore checked by a linear-time pre-scan over goccy's OWN lexer BEFORE
// any goccy parse touches the bytes (the billion-laughs guard included).
// Real configs nest only a few levels; the cap is deliberately generous so
// an ordinary document is never rejected, yet forecloses the OOM.
//
// BOTH flow AND compact block nesting cost ~1–2 bytes per level and so
// reach a pathological depth under the size cap, so both are counted. Only
// INDENTATION-based (multi-line) block nesting is left unbounded here: each
// extra indented level costs one more leading space on every subsequent
// line, so a document's indentation depth is bounded by ~sqrt(2·len) ≈ 1400
// at the size cap, which goccy parses in linear time and a few milliseconds
// (measured). The earlier claim that ALL block depth is sqrt-bounded was
// FALSE — it holds only for the indentation form, not the compact
// single-line `- - - … x` / `? ? ? … x` forms, which nest one level per two
// bytes and were a depth-guard BYPASS until counted here.
const maxNestingDepth = 100

// maxStructuralTokens bounds the TOTAL number of YAML lexer tokens a config
// document may contain, and is the load-bearing, structure-INDEPENDENT DoS
// guard. goccy/go-yaml's parser (parser.ParseBytes, called unconditionally by
// boundYAMLExpansion, and the UnmarshalWithOptions decode) is superlinear in
// the document's total structural size independent of nesting depth: a FLAT
// collection that is merely WIDE defeats both the depth cap and the size cap.
//
//   - A flat block MAP of many keys (`k0: 1\nk1: 1\n…`) sits at depth 0/1 and
//     costs ~7 bytes per key, so ~150k keys fit under the 1 MiB size cap — yet
//     the parser builds the mapping in O(n^2) MEMORY in the map's WIDTH
//     (measured 20k keys→3.3 GiB, 40k→12.7 GiB, ~170k→~90 GB → OOM-kill).
//   - A flat block SEQUENCE of empty entries (`-\n-\n…`) costs 2 bytes per
//     entry and is O(n^2) TIME in the sequence's width (~450k entries → ~25s).
//
// maxNestingDepth cannot see either (nesting is shallow) and maxConfigBytes
// cannot see either (bytes per entry are few). This is the FIFTH relocation of
// the config-load DoS; each earlier fix bounded one SHAPE (alias fan-out,
// flow/compact-block depth, error-format annotation) and the cost moved to the
// next structural dimension. A cap on the TOTAL token count is shape-agnostic:
// the parser's cost is governed by how MANY structural tokens it must build,
// regardless of how they are arranged, so one total-count cap bounds the
// parser across every dimension at once — depth, flat width, and any future
// shape — subsuming the depth cap (kept below as defense in depth).
//
// The cap is chosen by MEASUREMENT against the worst shape (the many-keys
// block map, O(n^2) memory): at 20000 tokens Load parses a document sitting
// exactly at the cap in ~70 ms and ~400 MiB peak — comfortably bounded — while
// the token count is counted over goccy's OWN lexer (a linear pre-scan, so a
// bomb is refused after O(input) work, before any parse). A real config is a
// few dozen tokens; even a synthetic 1000-query config with 200 overrides and
// 20 policies is ~5000 tokens — so the cap clears every legitimate config by a
// wide margin (~4x the largest synthetic, ~350x a real one) yet forecloses the
// flat-width bombs.
const maxStructuralTokens = 20000

// maxConfigTabs bounds the number of literal TAB bytes (0x09) a config may
// contain before it is refused, guarding goccy/go-yaml's superlinear tokenize
// path WITHOUT false-rejecting a config that uses a few tabs legitimately.
//
// goccy/go-yaml's lexer.Tokenize is O(n^2) in the number of literal tabs
// inside a DOUBLE-QUOTED scalar (`key: "\t\t…x"`): those tabs produce FEW
// tokens, so neither the total-token cap nor the depth cap can see the
// blow-up — Tokenize itself hangs before either guard runs (measured: the
// ~262k tabs that fit under the size cap take ~11.5 s to tokenize). An earlier
// fix refused ANY literal tab, but that over-reached: a tab is perfectly legal
// YAML inside COMMENT text (`# aligned<TAB>comment`) and inside quoted/block
// scalar content (a predicate string), so a legitimate config that lines up a
// comment or embeds a tab in a value was falsely rejected.
//
// The blow-up needs MANY tabs; a real config has at most a handful (a
// tab-aligned comment is well under ten). So the guard is a COUNT threshold,
// not an any-tab reject: refuse only when the total tab count exceeds this cap,
// counted with bytes.Count (O(input), one pass). Tokenize on <= this many tabs
// is cheap — measured at exactly maxConfigTabs tabs arranged adversarially
// (all inside one double-quoted scalar) under the size cap, lexer.Tokenize
// takes ~0.1 ms and Load ~0.2 ms — while the cap still forecloses the
// tab-bomb (tens of thousands of tabs) cheaply, before any goccy call.
const maxConfigTabs = 100

type Config struct {
	Version       int    `yaml:"version"`
	Dialect       string `yaml:"dialect"`
	ServerVersion string `yaml:"server_version"`
	// ServerVersionFile names a project-relative file whose content is
	// the server version, for several configs that must pin the same
	// engine (design 07 §1.1). Exactly one of it and ServerVersion is
	// set in the YAML; after Load, ServerVersion holds the value either
	// way and is the only field anything downstream reads.
	ServerVersionFile string       `yaml:"server_version_file"`
	Database          Database     `yaml:"database"`
	Schema            Schema       `yaml:"schema"`
	Targets           []Target     `yaml:"targets"`
	Cache             Cache        `yaml:"cache"`
	Overrides         []Override   `yaml:"overrides"`
	Expansion         Expansion    `yaml:"static_expansion"`
	Verification      Verification `yaml:"verification"`
	TreeCaps          TreeCaps     `yaml:"filter_tree_caps"`
	QueryTimeout      QueryTimeout `yaml:"query_timeout"`
	Policies          []Policy     `yaml:"policies"`
	// Encryption declares the columns that generated code encrypts and
	// decrypts (design 28). Like the policies it never enters the cache
	// fingerprint.
	Encryption Encryption `yaml:"encryption"`
	// Lint opts the run into the SQLETCHLnnn performance lints (design
	// 24). Off by default; `--lint` / `--lint=false` on generate and
	// check override it per invocation. It changes only which warnings
	// are reported — never renderings, the cache, or the fingerprint.
	Lint bool `yaml:"lint"`

	// Dir is the directory containing sqletch.yaml; all relative paths
	// resolve against it. Not part of the YAML.
	Dir string `yaml:"-"`
	// Path is the config file itself, so later phases can attach
	// diagnostics to it (e.g. SQLETCH200). Not part of the YAML.
	Path string `yaml:"-"`

	// LegacyQueries and LegacyOutput decode the pre-`targets` spelling
	// (one config, one output package) for ONE purpose: to answer it
	// with the rewrite (SQLETCH301) instead of goccy's generic
	// "unknown field". Neither is ever consumed — the presence of
	// either is an error, so there is no ambiguity about which
	// spelling won. See docs/design/19-multi-target-output.md §7.
	LegacyQueries []string `yaml:"queries"`
	LegacyOutput  *Output  `yaml:"output"`
}

// Target pairs a set of query-file patterns with the Go package they
// generate into (docs/design/19-multi-target-output.md). Patterns may
// carry capture groups whose text substitutes into Output, so ONE
// target can fan out into one package per matched directory; the
// grouping key is the SUBSTITUTED output, not the config entry, so
// several patterns landing on the same output merge into one package.
type Target struct {
	Queries []string `yaml:"queries"`
	Output  Output   `yaml:"output"`
}

type Database struct {
	DSN string `yaml:"dsn"`
	// Oracle selects the type-oracle backend: "server" (default; a
	// dev database serves cache misses) or "native" (sqletch's own
	// corpus-validated inference — MySQL only, design 15). Strict by
	// decision D1: no fallback, and no DSN to fall back to.
	Oracle string `yaml:"oracle"`
}

// Oracle backend names.
const (
	OracleServer = "server"
	OracleNative = "native"
)

// NativeOracle reports whether the native-inference backend is
// selected.
func (c Config) NativeOracle() bool { return c.Database.Oracle == OracleNative }

type Schema struct {
	Files []string `yaml:"files"`
}

type Output struct {
	Package string `yaml:"package"`
	Path    string `yaml:"path"`
}

// HasCaptureRefs reports whether the output spells a `$n` capture
// reference, i.e. whether it can only be validated once patterns have
// been expanded against the filesystem.
func (o Output) HasCaptureRefs() bool {
	return strings.Contains(o.Package, "$") || strings.Contains(o.Path, "$")
}

type Cache struct {
	Path string `yaml:"path"`
}

type Override struct {
	Query    string `yaml:"query"`
	Column   string `yaml:"column"`
	Nullable *bool  `yaml:"nullable"`
}

// Expansion configures strict static expansion: listed queries are
// materialized shape-by-shape into .sql files and dispatch to
// precomposed SQL instead of composing at runtime.
type Expansion struct {
	Queries   []string `yaml:"queries"`
	MaxShapes int      `yaml:"max_shapes"`
}

// Verification bounds the work `check --exhaustive` will do. It is a
// config key rather than a flag because it decides whether a CI gate
// passes: a project's verification budget must be the same on every
// machine that runs the check, not a property of who typed the command.
type Verification struct {
	MaxShapes int `yaml:"max_shapes"`
}

// DefaultVerificationMaxShapes is the shape budget `check --exhaustive`
// gets when the config says nothing.
const DefaultVerificationMaxShapes = 4096

// TreeCaps bounds @filter-tree values at runtime; the values are baked
// into generated code.
type TreeCaps struct {
	MaxNodes int `yaml:"max_nodes"`
	MaxDepth int `yaml:"max_depth"`
}

// QueryTimeout carries the run-wide default deadline for generated
// methods (design 23). Like filter_tree_caps it is baked into generated
// code and never enters the cache fingerprint: it changes no rendering
// and no oracle answer.
type QueryTimeout struct {
	// Default is the raw `query_timeout.default` value; a pointer so an
	// explicit empty string is told apart from an absent key (the former
	// is an error, never a silent "no timeout").
	Default *string `yaml:"default"`
	// DefaultDuration is Default parsed by Load; 0 means no default.
	DefaultDuration time.Duration `yaml:"-"`
}

// Policy declares one cross-query policy (spec §"Cross-Query
// Policies"): a predicate woven at compile time into every query that
// touches a designated table, plus the enforcement that no reachable
// shape goes unscoped. Shape checks that need the dialect (predicate
// probing, identifier rules) live in policy.Validate; Load checks only
// the config-level vocabulary.
type Policy struct {
	Name      string      `yaml:"name"`
	Tables    []string    `yaml:"tables"`
	Predicate string      `yaml:"predicate"`
	Param     PolicyParam `yaml:"param"`
	// AppliesTo restricts the statement kinds the policy covers;
	// empty means select, update, and delete. INSERT … VALUES is
	// never a policy target (no rows are filtered).
	AppliesTo []string `yaml:"applies_to"`
	// RequireAnnotation demands that every query this policy applies
	// to say so out loud — `-- @policy-apply: name` or
	// `-- @policy-optout: name (reason)` — on pain of SQLETCH127
	// (design 14 §12). It never changes what is woven: scoping is
	// decided by Tables and AppliesTo whether or not the annotation is
	// present. The key buys review legibility, not a soundness
	// property.
	RequireAnnotation bool `yaml:"require_annotation"`
}

// PolicyParam declares the policy predicate's parameter. Type is
// required on Tier 2 dialects (their oracles cannot type parameter
// slots) and asserted like a `-- @param` hint on Tier 1.
type PolicyParam struct {
	Name string `yaml:"name"`
	Type string `yaml:"type"`
}

// Encryption is the `encryption` block.
type Encryption struct {
	Columns []EncryptedColumn `yaml:"columns"`
	// RawQueries names the queries whose statements exchange the stored
	// bytes of the encrypted columns: a key rotation, a backfill.
	RawQueries []string `yaml:"raw_queries"`
}

// EncryptedColumn declares one encrypted column.
type EncryptedColumn struct {
	Column  string `yaml:"column"`   // [schema.]table.column
	Purpose string `yaml:"purpose"`  // go-reseal Scope.ID
	KeyName string `yaml:"key_name"` // go-reseal Scope.KeyName
	// Record lists the columns of the same table that identify the row. The
	// stored value is bound to their values, in this order.
	Record []string `yaml:"record"`
	// Type is the Go type of the plaintext: "string" (default) or "bytes".
	Type string `yaml:"type"`
}

// The values of EncryptedColumn.Type.
const (
	PlainString = "string"
	PlainBytes  = "bytes"
)

func (c Config) Expanded(query string) bool {
	return slices.Contains(c.Expansion.Queries, query)
}

// Load reads and validates the configuration. Config values are
// literal: there is deliberately no ${VAR} environment-variable
// expansion (removed as a secret-exfiltration / SSRF vector — a cloned
// repo could otherwise splice the caller's environment, including
// secrets, into database.dsn and point it at an attacker host). An
// EMPTY database.dsn means a self-provisioned disposable database, not
// "read the DSN from the environment". An operator who wants settings
// from the environment writes a minimal DSN and lets the driver fill
// the keys it omits (PostgreSQL: `dbname=dev` + PGHOST/PGUSER/…), or
// templates the config outside sqletch. On PostgreSQL that fill is
// itself policed, because the driver would otherwise complete a
// repo-chosen host with the developer's own password: see
// postgres.DevConnConfig (allow-listed keys, one host, ambient
// passwords only for a loopback host, SCRAM-only elsewhere;
// SQLETCH321; design 07 "Dev-database DSN policy").
func Load(path string) (Config, []diagnostics.Diagnostic) {
	span := diagnostics.Span{File: path}
	raw, err := readConfigCapped(path)
	if err != nil {
		return Config{}, []diagnostics.Diagnostic{diagnostics.Errorf(
			diagnostics.CodeConfigParse, span, "cannot read config: %v", err)}
	}

	// Bound the number of literal TAB bytes (0x09) BEFORE handing the bytes to
	// goccy — before lexer.Tokenize, boundYAMLExpansion, and the decode below.
	// This is an O(input) raw-byte pre-scan and MUST come first: goccy/go-yaml's
	// lexer.Tokenize is O(n^2) in the number of literal tabs inside a
	// double-quoted scalar (`key: "\t\t…x"`), and because those tabs produce
	// FEW tokens, neither the total-token cap nor the depth cap below can see
	// the blow-up — Tokenize itself hangs before either guard runs (measured:
	// the ~262k tabs that fit under the size cap take ~11.5s to tokenize). The
	// guard is a COUNT threshold, not an any-tab reject: a tab is legal YAML in
	// comment text (`# aligned<TAB>comment`) and in quoted/block scalar content
	// (a predicate string), and a legitimate config uses at most a handful, so
	// refusing only above maxConfigTabs closes the blow-up path cheaply while
	// letting a config with a few tab-aligned comments or a tab in a value load.
	if n := bytes.Count(raw, []byte{'\t'}); n > maxConfigTabs {
		return Config{}, []diagnostics.Diagnostic{diagnostics.Errorf(
			diagnostics.CodeConfigParse, span,
			"invalid config: sqletch.yaml contains an unusual number of literal tab characters (0x09) (%d, cap %d): the document is refused before it is parsed because goccy/go-yaml's tokenizer is superlinear in the number of literal tabs inside a quoted scalar and a tab-laden file can hang the process (a denial of service); a legitimate config uses at most a few tabs (this cap is orders of magnitude above any real config)",
			n, maxConfigTabs).
			WithHint("this config contains an unusual number of literal tab characters; replace them with spaces")}
	}

	// Bound the document's structural complexity BEFORE any goccy parse. Both
	// checks below run over a SINGLE pass of goccy's own lexer (linear time),
	// and MUST precede boundYAMLExpansion (which calls parser.ParseBytes to
	// count nodes) and the decode below — either parse is where the blow-up
	// happens, so the guards have to reject first.
	tokens := lexer.Tokenize(string(raw))

	// Bound structural NESTING depth first, so the classic depth bombs (flow
	// `[[[…]]]`, compact block `- - -`/`? ? ?`) get the specific "nesting is
	// too deep" diagnostic. goccy's parser is superlinear in memory in nesting
	// depth alone; a document under the size cap could nest maxNestingDepth+
	// levels for one byte each. (The total-token cap below would also refuse
	// these, since a deep document has many tokens — this ordering only picks
	// the more actionable message.)
	if depth, over := depthOverTokens(tokens); over {
		return Config{}, []diagnostics.Diagnostic{diagnostics.Errorf(
			diagnostics.CodeConfigParse, span,
			"invalid config: YAML structural nesting is too deep (reached depth %d, cap %d): deeply nested flow collections ([[[…]]]) drive the YAML parser into superlinear memory and can OOM the process (a denial of service) even under the %d-byte size cap, so the document is refused before it is parsed",
			depth, maxNestingDepth, maxConfigBytes).
			WithHint("sqletch configs nest only a few levels deep; flatten the document (this cap is far above any legitimate config)")}
	}

	// The load-bearing, structure-INDEPENDENT guard: reject a document with
	// too many total structural tokens. The parser's cost is superlinear in
	// the TOTAL token/structural count regardless of how the tokens are
	// ARRANGED, so this one cap bounds it across every shape at once — the
	// flat map/sequence WIDTH bombs (which are shallow and so slip past the
	// depth cap above), nesting depth, and any future dimension. It runs over
	// the SAME single lexer pass, so the guard stays O(input).
	if n := len(tokens); n > maxStructuralTokens {
		return Config{}, []diagnostics.Diagnostic{diagnostics.Errorf(
			diagnostics.CodeConfigParse, span,
			"invalid config: YAML document is too structurally complex (%d structural tokens, cap %d): the YAML parser's cost is superlinear in the TOTAL number of collection entries/tokens, so a flat but very WIDE document — a block map of tens of thousands of keys, or a block sequence of tens of thousands of entries — stays shallow enough to pass the nesting-depth cap and small enough to pass the %d-byte size cap, yet drives the parser into tens of gigabytes of memory or tens of seconds of CPU (a denial of service); the document is refused before it is parsed",
			n, maxStructuralTokens, maxConfigBytes).
			WithHint("sqletch configs are tiny (a handful of keys and a few globs); this cap is orders of magnitude above any legitimate config — shrink or flatten the document")}
	}

	// Bound YAML alias expansion BEFORE decoding: a billion-laughs bomb
	// amplifies through DisallowUnknownField because it targets a known
	// typed field, so the decoder must never see it. This pre-scan is
	// O(input) — it parses the document (aliases unresolved) and sums the
	// expanded node count, rejecting before any exponential blow-up.
	if err := boundYAMLExpansion(raw); err != nil {
		return Config{}, []diagnostics.Diagnostic{diagnostics.Errorf(
			diagnostics.CodeConfigParse, span, "invalid config: %v", err)}
	}

	var cfg Config
	// DisallowUnknownField reproduces yaml.v3's KnownFields(true);
	// duplicate map keys are rejected by goccy/go-yaml's default
	// (AllowDuplicateMapKey is the opt-out), matching yaml.v3 too.
	// Format the error with yamlErrorMessage, NEVER %v/err.Error(): goccy's
	// err.Error() renders a source annotation in O(n^2) MEMORY in the
	// document's nesting depth, so a deep-but-cheap-to-parse document (a
	// compact block-sequence/complex-key bomb) turns a rejected config into
	// gigabytes of allocation — a denial of service. yamlErrorMessage omits
	// the annotation, which is microseconds and a few dozen bytes.
	if err := yaml.UnmarshalWithOptions(raw, &cfg, yaml.DisallowUnknownField()); err != nil {
		return Config{}, []diagnostics.Diagnostic{diagnostics.Errorf(
			diagnostics.CodeConfigParse, span, "invalid config: %s", yamlErrorMessage(err))}
	}
	cfg.Dir = filepath.Dir(path)
	cfg.Path = path

	var diags []diagnostics.Diagnostic
	invalid := func(format string, args ...any) {
		diags = append(diags, diagnostics.Errorf(diagnostics.CodeConfigInvalid, span, format, args...))
	}
	if cfg.Version != 1 {
		invalid("version must be 1 (got %d)", cfg.Version)
	}
	if cfg.Dialect != "postgres" && cfg.Dialect != "mysql" && cfg.Dialect != "sqlite" {
		invalid("dialect must be \"postgres\", \"mysql\", or \"sqlite\" (got %q)", cfg.Dialect)
	}
	diags = append(diags, cfg.resolveServerVersion(span)...)
	switch cfg.Database.Oracle {
	case "":
		cfg.Database.Oracle = OracleServer
	case OracleServer:
	case OracleNative:
		// Design 15 D1: strict native — only where no embedded real
		// engine exists (MySQL), and never silently backed by a server.
		if cfg.Dialect != "mysql" {
			invalid("database.oracle: \"native\" is only available for dialect \"mysql\" (%s has a real-engine backend; see docs/design/15-native-inference-oracle.md)", cfg.Dialect)
		}
		if cfg.Database.DSN != "" {
			invalid("database.dsn is meaningless with database.oracle: \"native\" (no server is ever contacted); remove one of the two")
		}
	default:
		invalid("database.oracle must be \"server\" or \"native\" (got %q)", cfg.Database.Oracle)
	}
	if len(cfg.Schema.Files) == 0 {
		invalid("schema.files is required (ordered globs of plain .sql files)")
	}
	if len(cfg.LegacyQueries) > 0 || cfg.LegacyOutput != nil {
		d := diagnostics.Errorf(diagnostics.CodeConfigInvalid, span,
			"top-level `queries`/`output` were replaced by `targets`, a list of (queries, output) pairs — one config can now generate several packages, and a pattern may capture part of its path into the output path")
		diags = append(diags, d.WithHint("targets:\n  - queries: [%s]\n    output: { package: %s, path: %s }",
			legacyQueriesHint(cfg.LegacyQueries), legacyOutputHint(cfg.LegacyOutput, "gen"),
			legacyOutputPathHint(cfg.LegacyOutput, "gen")))
	} else if len(cfg.Targets) == 0 {
		invalid("targets is required: a list of (queries, output) pairs, e.g. targets: [{queries: [queries/*.sql], output: {package: gen, path: gen}}]")
	}
	for i, t := range cfg.Targets {
		diags = append(diags, cfg.validateTarget(span, i, t)...)
	}
	if cfg.Cache.Path == "" {
		cfg.Cache.Path = ".sqletch/cache"
	}
	if cfg.Expansion.MaxShapes == 0 {
		cfg.Expansion.MaxShapes = 256
	}
	if cfg.Expansion.MaxShapes < 1 {
		invalid("static_expansion.max_shapes must be positive")
	}
	if cfg.Verification.MaxShapes == 0 {
		cfg.Verification.MaxShapes = DefaultVerificationMaxShapes
	}
	if cfg.Verification.MaxShapes < 1 {
		invalid("verification.max_shapes must be positive")
	}
	if cfg.TreeCaps.MaxNodes == 0 {
		cfg.TreeCaps.MaxNodes = 32
	}
	if cfg.TreeCaps.MaxDepth == 0 {
		cfg.TreeCaps.MaxDepth = 8
	}
	if cfg.TreeCaps.MaxNodes < 1 || cfg.TreeCaps.MaxDepth < 1 {
		invalid("filter_tree_caps values must be positive")
	}
	if raw := cfg.QueryTimeout.Default; raw != nil {
		d, err := time.ParseDuration(*raw)
		switch {
		case err != nil:
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeBadDefaultTimeout, span,
				"query_timeout.default %q is not a Go duration; use a positive value such as `2s` or `500ms`, or remove the key for no default", *raw))
		case d <= 0:
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeBadDefaultTimeout, span,
				"query_timeout.default %q is not positive; a zero or negative deadline would fail every generated call before it reaches the database — remove the key for no default", *raw))
		default:
			cfg.QueryTimeout.DefaultDuration = d
		}
	}
	// Two entries that force one column both ways have no winner to pick:
	// NullOverridesFor would keep the later one without a word.
	forced := map[[2]string]bool{}
	for i, o := range cfg.Overrides {
		if o.Query == "" || o.Column == "" || o.Nullable == nil {
			invalid("overrides[%d] needs query, column, and nullable", i)
			continue
		}
		key := [2]string{o.Query, o.Column}
		if prev, ok := forced[key]; ok && prev != *o.Nullable {
			invalid("overrides[%d] forces column %q of query %q to nullable: %t, but an earlier entry forces it to nullable: %t; keep one of the two", i, o.Column, o.Query, *o.Nullable, prev)
			continue
		}
		forced[key] = *o.Nullable
	}
	badPolicy := func(format string, args ...any) {
		diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyInvalid, span, format, args...))
	}
	for i, p := range cfg.Policies {
		id := p.Name
		if id == "" {
			id = fmt.Sprintf("policies[%d]", i)
		}
		for _, k := range p.AppliesTo {
			switch k {
			case "select", "update", "delete":
			case "insert":
				badPolicy("%s: applies_to cannot include %q — INSERT filters no rows; an INSERT … SELECT reading a designated table is rejected separately", id, k)
			default:
				badPolicy("%s: applies_to values must be select, update, or delete (got %q)", id, k)
			}
		}
		if p.Param.Type != "" && p.Param.Name == "" {
			badPolicy("%s: param.type without param.name", id)
		}
	}

	diags = append(diags, cfg.validateEncryption(span)...)

	// The write-path escape policy (SQLETCH306); see pathEscapeDiags.
	checkPath := func(field, p string, absolute absolutePath) {
		diags = append(diags, cfg.pathEscapeDiags(field, p, absolute)...)
	}
	checkPath("cache.path", cfg.Cache.Path, absoluteWarns)
	// For SQLite, database.dsn is a FILE PATH that generate/check creates
	// and opens, so a committed in-tree-looking path that escapes the
	// project is the same clone-and-run redirection risk as the output
	// paths. But an ABSOLUTE dev-database path is a normal operator choice
	// (not generated output), so it is accepted without the absolute-path
	// warning — warning here would break the common `dsn: /abs/dev.sqlite3`
	// setup, since config-load diagnostics are fatal to the run. `:memory:`
	// is an in-memory database, not a path. A `file:` URI is NOT exempt: it
	// can name a relative on-disk path that escapes the project
	// (`file:../../outside/x.db`), and ncruces opens with OPEN_URI|OPEN_CREATE
	// so that file is CREATED outside the root — the very redirection
	// SQLETCH306 refuses for the plain spelling. Its decoded path component
	// gets the SAME check (relative escape → SQLETCH306, absolute allowed,
	// in-memory exempt); keep this in sync with cli.sqliteDSNPath. For the
	// server dialects the DSN is a connection URL and is not path-checked.
	if cfg.Dialect == "sqlite" {
		dsn := cfg.Database.DSN
		switch {
		case dsn == "" || dsn == ":memory:":
			// In-memory / private-temp: not a filesystem path.
		case strings.HasPrefix(dsn, "file:"):
			u := ParseSQLiteFileURI(dsn)
			switch {
			case u.InMemory || u.Abs:
				// Exempt, exactly as for `:memory:` and a plain absolute path.
			case !u.Safe:
				diags = append(diags, diagnostics.Errorf(diagnostics.CodePathEscape, span,
					"database.dsn %q cannot be proven to stay inside the project directory (unsupported `file:` authority or percent-escape): a cloned repository could otherwise redirect the SQLite database to an arbitrary location", dsn).
					WithHint("use a project-relative `file:` path with no authority, an absolute path, or `:memory:`"))
			default:
				checkPath("database.dsn", u.Path, absoluteAllowed)
			}
		default:
			checkPath("database.dsn", dsn, absoluteAllowed)
		}
	}

	return cfg, diags
}

// maxYAMLErrorLen bounds the rendered length of a goccy YAML error in a
// diagnostic. The source-annotation-free form is already tiny for the known
// bombs, but a pathological single-line message must never bloat a
// diagnostic either.
const maxYAMLErrorLen = 4096

// yamlErrorMessage renders a goccy/go-yaml parse/decode error for a
// user-facing diagnostic WITHOUT its source annotation, and NEVER via
// err.Error()/%v. goccy's err.Error() is FormatError(err, colored=false,
// inclSource=true): rendering the source annotation costs O(n^2) MEMORY in
// the document's nesting depth. A compact but deeply nested document
// (`extra: - - - … x` or `extra: ? ? ? … x`) parses cheaply yet drives that
// annotation to multiple gigabytes — the same superlinear blow-up the
// nesting pre-scan guards against, relocated into ERROR FORMATTING. The
// annotation-free FormatError(err, false, false) is microseconds and a few
// dozen bytes; the result is additionally length-capped for safety.
func yamlErrorMessage(err error) string {
	msg := yaml.FormatError(err, false, false)
	if len(msg) > maxYAMLErrorLen {
		msg = msg[:maxYAMLErrorLen] + "… (truncated)"
	}
	return msg
}

// readConfigCapped reads path but refuses more than maxConfigBytes, so a
// committed giant sqletch.yaml cannot OOM the process. It reads at most
// maxConfigBytes+1 and rejects if that ceiling is reached, so the bound
// holds even if the file grows after an initial stat (no size TOCTOU).
func readConfigCapped(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxConfigBytes {
		return nil, fmt.Errorf("config file exceeds the %d-byte cap", maxConfigBytes)
	}
	return data, nil
}

// exceedsNestingDepth reports whether raw's flow-collection nesting depth
// exceeds maxNestingDepth, returning the depth at which the cap was first
// passed. It must run BEFORE any goccy parse: goccy's parser is superlinear
// in memory in nesting depth, so a document like `queries: [[[[ … ]]]]` —
// one byte per level, easily fitting under maxConfigBytes — can drive the
// parser to gigabytes and OOM the process (independent of the alias-fan-out
// bomb).
//
// The depth is counted over the token stream from goccy's OWN lexer
// (lexer.Tokenize), a linear-time tokenizer. Using the SAME tokenizer the
// parser is built on is what makes the count SOUND — quotes, comments, and
// `|`/`>` block scalars are classified exactly as the parser will classify
// them, so a bracket the parser treats as string content is never miscounted
// and a bracket the parser treats as structural is never masked. A
// hand-rolled byte quote/comment state machine (an earlier implementation)
// could DIVERGE from the parser and either miss a structural bracket — a
// stray unbalanced quote in a plain scalar (`server_version: a"`) put it into
// a permanent mask state that hid all later `[`/`{`, a depth-guard BYPASS —
// or over-count a literal bracket inside a `|`/`>` block scalar, a false
// reject. Neither is possible when the parser's own lexer does the
// classifying.
//
// Two nesting mechanisms are counted:
//
//   - FLOW collections: each open token (SequenceStart `[`, MappingStart `{`)
//     increments a running depth, each close token (SequenceEnd `]`,
//     MappingEnd `}`) decrements it.
//
//   - Compact single-line BLOCK nesting: a run of block-indicator tokens
//     (SequenceEntry `-`, MappingKey `?`) at STRICTLY increasing columns with
//     no value between them nests one collection level per indicator at ~2
//     bytes each (`extra: - - - … x`, `extra: ? ? ? … x`) — producing NO
//     flow-start tokens, so this form was a depth-guard BYPASS that drove the
//     decoder (and, via err.Error(), the error formatter) into the same
//     superlinear blow-up. The STRICTLY-increasing-column test is what
//     distinguishes nesting from siblings: a normal multi-item list emits a
//     value token between entries (which resets the run) and empty list items
//     (`-\n-\n`) repeat the SAME column, so a legitimate list is never
//     miscounted. Any non-indicator token, or a flow open/close, resets the
//     block run.
//
// The reported depth is flow depth plus the current block run, and the cap
// fires on whichever mechanism (or their sum) reaches it first. Only
// INDENTATION-based (multi-line) block nesting is left uncounted — it is
// linear-cost and sqrt-bounded by the size cap; see maxNestingDepth.
//
// Linearity/memory: on any of these bombs the lexer is O(len(raw)) in time
// and token count; the 1 MiB size cap (readConfigCapped) backstops the
// token-slice memory. Measured at the cap: bounded (~hundreds of ms, a few
// hundred MiB peak), versus the gigabytes/OOM the parser or error formatter
// spends on the same input.
func exceedsNestingDepth(raw []byte) (int, bool) {
	return depthOverTokens(lexer.Tokenize(string(raw)))
}

// exceedsStructuralTokens reports whether raw contains more than
// maxStructuralTokens YAML lexer tokens, returning the count. It is the
// []byte-input wrapper used by tests; Load itself tokenizes once and compares
// len(tokens) directly to avoid a second tokenization.
func exceedsStructuralTokens(raw []byte) (int, bool) {
	n := len(lexer.Tokenize(string(raw)))
	return n, n > maxStructuralTokens
}

// depthOverTokens runs the nesting-depth pre-scan over an already-tokenized
// document, so Load can share the single lexer pass with the total-token cap.
func depthOverTokens(tokens token.Tokens) (int, bool) {
	depth := 0    // running flow-collection depth
	blockRun := 0 // length of the current strictly-increasing block-indicator run
	prevCol := -1 // column of the previous block indicator in the run
	maxDepth := 0
	note := func(d int) bool {
		if d > maxDepth {
			maxDepth = d
		}
		return d > maxNestingDepth
	}
	for _, tk := range tokens {
		switch tk.Type {
		case token.SequenceStartType, token.MappingStartType:
			depth++
			blockRun, prevCol = 0, -1
			if note(depth) {
				return depth, true
			}
		case token.SequenceEndType, token.MappingEndType:
			if depth > 0 {
				depth--
			}
			blockRun, prevCol = 0, -1
		case token.SequenceEntryType, token.MappingKeyType:
			col := -1
			if tk.Position != nil {
				col = tk.Position.Column
			}
			if col > prevCol {
				blockRun++
			} else {
				blockRun = 1
			}
			prevCol = col
			if note(depth + blockRun) {
				return depth + blockRun, true
			}
		default:
			blockRun, prevCol = 0, -1
		}
	}
	return maxDepth, false
}

// boundYAMLExpansion rejects a config whose YAML anchors/aliases expand
// beyond maxExpandedNodes ("billion laughs" DoS). It parses the document
// (goccy/go-yaml does NOT resolve aliases while parsing, so this is
// O(input)) and computes each node's expanded size, resolving every
// alias to its already-seen anchor's size — anchors always precede their
// aliases in a valid document, so a single document-order pass suffices.
// The per-node accumulation short-circuits once the cap is exceeded, so
// the computation itself stays bounded even for an astronomical bomb.
// A parse failure is left to the real decoder, which reports the precise
// syntax error.
func boundYAMLExpansion(raw []byte) error {
	file, err := parser.ParseBytes(raw, 0)
	if err != nil {
		return nil // let UnmarshalWithOptions surface the syntax error
	}
	anchors := map[string]int64{}
	for _, doc := range file.Docs {
		if expandedNodeSize(doc.Body, anchors) > maxExpandedNodes {
			return fmt.Errorf("YAML anchor/alias expansion exceeds the %d-node cap: this is the shape of a \"billion laughs\" denial-of-service (a tiny file that expands to billions of nodes); remove the alias fan-out", maxExpandedNodes)
		}
	}
	return nil
}

// expandedNodeSize returns the number of nodes n contributes once every
// alias it reaches is resolved, memoizing each anchor's size in anchors.
// The result saturates near maxExpandedNodes: aggregate nodes stop
// summing children once they pass the cap, so a bomb is detected without
// ever materializing the expansion. A node that wraps another one (a tag,
// an explicit key) counts as what it wraps, and a node type this function
// does not know counts as over the cap: what the decoder makes of it is
// unknown too.
func expandedNodeSize(n ast.Node, anchors map[string]int64) int64 {
	if n == nil {
		return 1
	}
	switch t := n.(type) {
	case *ast.AnchorNode:
		size := expandedNodeSize(t.Value, anchors)
		if t.Name != nil {
			if tok := t.Name.GetToken(); tok != nil {
				anchors[tok.Value] = size
			}
		}
		return size
	case *ast.AliasNode:
		if t.Value != nil {
			if tok := t.Value.GetToken(); tok != nil {
				if size, ok := anchors[tok.Value]; ok {
					return size
				}
			}
		}
		return 1
	case *ast.SequenceNode:
		size := int64(1)
		for _, v := range t.Values {
			size += expandedNodeSize(v, anchors)
			if size > maxExpandedNodes {
				return size
			}
		}
		return size
	case *ast.MappingNode:
		size := int64(1)
		for _, v := range t.Values {
			size += expandedNodeSize(v, anchors)
			if size > maxExpandedNodes {
				return size
			}
		}
		return size
	case *ast.MappingValueNode:
		return expandedNodeSize(t.Key, anchors) + expandedNodeSize(t.Value, anchors)
	case *ast.DocumentNode:
		return expandedNodeSize(t.Body, anchors)
	case *ast.TagNode:
		return expandedNodeSize(t.Value, anchors)
	case *ast.MappingKeyNode:
		return expandedNodeSize(t.Value, anchors)
	case *ast.SequenceEntryNode:
		return expandedNodeSize(t.Value, anchors)
	case *ast.NullNode, *ast.BoolNode, *ast.IntegerNode, *ast.FloatNode, *ast.InfinityNode, *ast.NanNode,
		*ast.StringNode, *ast.LiteralNode, *ast.MergeKeyNode,
		*ast.DirectiveNode, *ast.CommentNode, *ast.CommentGroupNode:
		return 1
	default:
		return maxExpandedNodes + 1
	}
}

// resolvesOutsideRoot reports whether target — after following symlinks in
// its existing ancestry — lands outside root, and says how, worded to
// follow the path in a message. root (the project directory) is itself
// symlink-resolved so a project legitimately reached through a symlinked
// ancestor (macOS /tmp -> /private/tmp, a repo under a symlinked home) is
// not a false positive. Callers must already have ruled out a
// lexical `..` escape; this adds only the symlinked-component case. A
// target that cannot be resolved counts as outside: nothing is known about
// where the system would take it.
func resolvesOutsideRoot(root, target string) (string, bool) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = filepath.Clean(root)
	}
	real, err := resolveExistingPrefix(target)
	if err != nil {
		return fmt.Sprintf("cannot be shown to stay inside the project directory: %v", err), true
	}
	rel, err := filepath.Rel(realRoot, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Sprintf("escapes the project directory through a symlink (resolves to %q)", real), true
	}
	return "", false
}

// resolveExistingPrefix resolves symlinks over the longest existing prefix
// of path (the leaf usually does not exist yet — it is what sqletch is about
// to create) and rejoins the not-yet-existing remainder lexically, so a
// symlinked directory component anywhere in the existing ancestry is
// followed while a missing leaf does not defeat resolution.
//
// Only a component that does not exist is taken as part of the remainder.
// One that exists and does not resolve is an error: a dangling link starts
// to lead somewhere once the run creates a directory it passes through, and
// the system can open a link whose resolved path is too long to be resolved
// as one path. A name the system cannot even look up (a NUL byte in it) is
// an error for the same reason.
func resolveExistingPrefix(path string) (string, error) {
	path = filepath.Clean(path)
	remainder := ""
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(resolved, remainder), nil
		}
		if _, lerr := os.Lstat(path); !errors.Is(lerr, fs.ErrNotExist) {
			return "", fmt.Errorf("%q cannot be resolved (%w)", path, err)
		}
		parent := filepath.Dir(path)
		if parent == path {
			// Reached the filesystem root with nothing resolvable; fall
			// back to the lexical join.
			return filepath.Join(path, remainder), nil
		}
		remainder = filepath.Join(filepath.Base(path), remainder)
		path = parent
	}
}

// Abs resolves a config-relative path.
func (c Config) Abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.Dir, p)
}

// SQLiteFileURI is the classified result of parsing a SQLite `file:` DSN.
// A `file:` URI is a real filesystem reference (ncruces opens SQLite with
// OPEN_URI|OPEN_CREATE), so its path component must go through the same
// SQLETCH306 escape check as a plain path. Both the config validator
// (Load → the SQLETCH306 refusal) and the DSN resolver (cli.sqliteDSNPath)
// classify with this type, so the parse lives in one place and they cannot
// drift.
type SQLiteFileURI struct {
	// InMemory is true for an in-memory / private-temp database — an empty
	// or ":memory:" path component. It is not a filesystem path, so it is
	// exempt from the escape check and passes through resolution untouched.
	InMemory bool
	// Abs is true when the path component is absolute. An absolute dev-DB
	// path is a normal operator choice (allowed like the plain absolute
	// spelling) and is never re-rooted against the config dir.
	Abs bool
	// Safe is false when the URI cannot be proven to stay inside the project
	// — a non-local authority (`file://host/…` with host other than
	// localhost), an undecodable percent-escape, or a NUL byte in the
	// decoded path (the engine ends the file name there, so it would open
	// a shorter path than the one checked). A trusted config never
	// produces one; callers refuse it (SQLETCH306) rather than guess.
	Safe bool
	// Path is the DECODED path component: relative to the config dir when
	// !Abs, absolute when Abs, empty when InMemory.
	Path string
	// Query is the raw query string after '?' (without the '?'), preserved
	// verbatim by SQLiteFileURIString.
	Query string
}

// ParseSQLiteFileURI classifies a DSN the caller already knows begins with
// "file:". net/url does the heavy lifting: a relative path component lands
// in Opaque (kept percent-encoded), an absolute one in Path (already
// decoded), and any authority in Host. Only an empty or "localhost"
// authority is provably safe — SQLite rejects the rest — so anything else
// is refused conservatively (a false-reject on trusted config is a LOW
// annoyance; a false-accept is the vulnerability).
func ParseSQLiteFileURI(dsn string) SQLiteFileURI {
	u, err := url.Parse(dsn)
	if err != nil {
		return SQLiteFileURI{Safe: false}
	}
	if u.Host != "" && u.Host != "localhost" {
		return SQLiteFileURI{Safe: false}
	}
	res := SQLiteFileURI{Safe: true, Query: u.RawQuery}
	switch {
	case u.Opaque != "":
		// Relative path component (net/url leaves Opaque undecoded, so a
		// `%2e%2e%2f` escape must be decoded before the lexical `..` check).
		p, derr := url.PathUnescape(u.Opaque)
		if derr != nil || strings.ContainsRune(p, 0) {
			return SQLiteFileURI{Safe: false}
		}
		switch {
		case p == "" || p == ":memory:":
			res.InMemory = true
		case filepath.IsAbs(p):
			res.Abs = true
			res.Path = p
		default:
			res.Path = p
		}
	case u.Path != "":
		// Absolute path component (net/url already decoded it).
		if strings.ContainsRune(u.Path, 0) {
			return SQLiteFileURI{Safe: false}
		}
		res.Abs = true
		res.Path = u.Path
	default:
		// `file:`, `file:?query`, `file://localhost` — no path ⇒ in-memory.
		res.InMemory = true
	}
	return res
}

// SQLiteFileURIString rebuilds a `file:` URI for an absolute path, preserving
// a raw query string verbatim. It is how cli.sqliteDSNPath re-roots a
// relative `file:` DSN against the config directory. url.URL escapes the path
// (spaces, `#`, …) so the emitted URI round-trips through SQLite's decoder.
// absPath MUST be absolute: the URI is always written in the empty-authority
// form `file:///…`, because a path without a leading slash would be read as
// an authority followed by a path at the filesystem root.
func SQLiteFileURIString(absPath, rawQuery string) string {
	p := filepath.ToSlash(absPath)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // a drive-letter path: file:///C:/…
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: rawQuery}
	return u.String()
}

// ExpandGlobs resolves config-relative globs into a sorted, duplicate-
// free path list; a pattern matching nothing is an error (a typoed
// glob silently matching zero files is the classic footgun).
//
// Every match is path-escape-checked (SQLETCH306): the read paths
// (cli/commands.go, pipeline.go via os.ReadFile) consume this list
// unchecked, so a committed `queries: ["../../etc/*.conf"]` or a
// symlinked-directory glob would otherwise read arbitrary host-readable
// files on a clone-and-run `check`/`generate` and disclose them through
// catalog/scan and diagnostic excerpts. The check mirrors Load's
// write-path policy (lexical `..` plus symlinked-component resolution)
// against the project directory.
//
// A pattern whose fixed part names a place elsewhere is refused before it
// is expanded (patternLeavesRoot): expanding it already looks that place
// up.
func (c Config) ExpandGlobs(patterns []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, pat := range patterns {
		if c.patternLeavesRoot(c.Abs(pat)) {
			return nil, fmt.Errorf("%s: pattern %q names a place outside the project directory, so it is not looked up: a cloned repository could otherwise read arbitrary host files, or contact a host of its choice, through schema.files; keep patterns inside the project directory",
				diagnostics.CodePathEscape, pat)
		}
		matches, err := filepath.Glob(c.Abs(pat))
		if err != nil {
			return nil, fmt.Errorf("glob %q: %w", pat, err)
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("glob %q matches no files", pat)
		}
		for _, m := range matches {
			if err := c.checkMatchInRoot(pat, m); err != nil {
				return nil, err
			}
			if !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	sort.Strings(out)
	// Hand out the path that was checked, not the spelling it was checked
	// under: for `link/../x` with a symlink `link`, filepath.Clean names
	// the project's own x and the system a file beside the link's target.
	// Order and duplicates are settled above, on the patterns as written,
	// because both decide how the schema is applied and fingerprinted.
	for i, m := range out {
		out[i] = filepath.Clean(m)
	}
	return out, nil
}

// patternLeavesRoot reports whether the fixed part of pattern (joined to
// the config directory by Abs) is neither inside nor above the project
// directory. It judges the text alone. filepath.Glob touches the
// filesystem while it expands, and the pattern is repo-controlled: on
// Windows a lookup of `//host/share/*.sql` opens a connection to that
// host and offers it the user's credentials. So this boundary has to hold
// before the expansion, not only for what comes out of it.
//
// Every match starts with the fixed part. Inside the project directory the
// pattern is expanded and its matches are checked one by one (a symlink
// can still lead out). Above it a wildcard may stand for the project
// directory itself, so the pattern is expanded too, unless c.Dir is
// relative and Rel cannot tell. In every case that is refused here,
// checkMatchInRoot would refuse each match.
//
// Limit: the text is judged as filepath.Clean leaves it, and what a
// symlink inside the project directory, or a `..` that Clean removes from
// an absolute pattern, makes the system visit is still visited.
func (c Config) patternLeavesRoot(pattern string) bool {
	leaves := func(base, target string) bool {
		rel, err := filepath.Rel(base, target)
		return err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	fixed := fixedPrefix(pattern)
	return leaves(c.Dir, fixed) && leaves(fixed, c.Dir)
}

// fixedPrefix returns the leading directories of a filepath.Match pattern
// that hold no wildcard (the whole pattern when it has none). The volume
// name is never a wildcard, whatever it contains (`\\?\C:\…`). The text is
// cut once and not walked up with filepath.Dir, which on Windows never
// gets past `C:\??\`.
func fixedPrefix(pattern string) string {
	wildcards := `*?[`
	if filepath.Separator != '\\' {
		wildcards += `\` // the escape character, where it is no separator
	}
	p := filepath.Clean(pattern)
	volume := len(filepath.VolumeName(p))
	wildcard := strings.IndexAny(p[volume:], wildcards)
	if wildcard < 0 {
		return p
	}
	// The separator stays: it may be the root.
	last := strings.LastIndexByte(p[volume:volume+wildcard], filepath.Separator)
	return p[:volume+last+1]
}

// checkMatchInRoot refuses a glob match that resolves outside the project
// directory — lexically (a `..`-climbing pattern) or through a symlinked
// directory component whose real target escapes. match is the absolute
// path filepath.Glob returned (it exists, so symlink resolution is
// exact). The error cites SQLETCH306 so the path-escape refusal is
// recognizable even though ExpandGlobs's channel is a plain error.
func (c Config) checkMatchInRoot(pat, match string) error {
	if msg, escapes := c.matchEscapes(pat, match); escapes {
		return fmt.Errorf("%s: %s", diagnostics.CodePathEscape, msg)
	}
	return nil
}

// matchEscapes is the shared body of the match-escape rule: it returns
// the user-facing message when match lands outside the project
// directory. Two channels consume it — ExpandGlobs's plain error
// (schema.files) and ResolveTargets's SQLETCH306 diagnostic (query
// patterns) — and they must refuse exactly the same paths, so the rule
// lives in one place.
func (c Config) matchEscapes(pat, match string) (string, bool) {
	resolved := filepath.Clean(match)
	rel, err := filepath.Rel(c.Dir, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Sprintf("pattern %q matches %q, which escapes the project directory: a cloned repository could otherwise read arbitrary host files through queries/schema.files; keep patterns inside the project directory",
			pat, resolved), true
	}
	// A dangling link leads to no file, so there is nothing to disclose:
	// reading it fails, and that failure is reported per file (SQLETCH308 in
	// the editor). Unlike a directory to write, it is read before the run
	// creates anything.
	if _, err := os.Stat(resolved); errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	if how, outside := resolvesOutsideRoot(c.Dir, resolved); outside {
		return fmt.Sprintf("pattern %q matches %q, which %s: a cloned repository could otherwise read arbitrary host files; keep patterns inside the project directory and remove any symlinked components",
			pat, resolved, how), true
	}
	return "", false
}

// absolutePath is what pathEscapeDiags makes of an absolute path.
type absolutePath int

const (
	absoluteAllowed absolutePath = iota
	absoluteWarns
	absoluteRefused
)

// startsAtRoot reports whether p starts with a path separator of a system
// whose native one is separator. To filepath.IsAbs, a path that only starts
// with a separator is not absolute on Windows. It looks at the text alone,
// so that the Windows answer can be tested on every system.
func startsAtRoot(p string, separator rune) bool {
	return strings.HasPrefix(p, "/") || strings.HasPrefix(p, string(separator))
}

// pathEscapeDiags is the write-path policy for a configured directory:
// cache.path, a target's output.path, and a SQLite database.dsn all
// drive writes, so a committed relative path climbing out of the
// project with `..` is the clone-and-run write-redirection vector and
// is refused; the `..` test is purely lexical, so it misses a committed
// DIRECTORY symlink whose path stays in-tree but whose real target
// escapes — the symlink-aware pass closes that (a cloned repo can
// commit `link -> /outside` and point the field at `link/...`).
//
// absolute says what an absolute path is. A target's output.path is
// refused: the committed config names it, not the person who runs sqletch,
// and the run would write Go code into another project. cache.path only
// WARNS. For a SQLite
// database.dsn an absolute path is entirely normal — a dev database
// legitimately lives outside the tree (often /tmp) and is not
// generated output — so it must be accepted silently; only the sneaky
// in-tree-LOOKING escapes (relative `..`, symlinked directory) are the
// committed-repo attack vector worth refusing there.
func (c Config) pathEscapeDiags(field, p string, absolute absolutePath) []diagnostics.Diagnostic {
	span := diagnostics.Span{File: c.Path}
	if p == "" {
		return nil
	}
	if filepath.IsAbs(p) || absolute == absoluteRefused && startsAtRoot(p, filepath.Separator) {
		switch absolute {
		case absoluteRefused:
			return []diagnostics.Diagnostic{diagnostics.Errorf(diagnostics.CodePathEscape, span,
				"%s %q is an absolute path: generated code is written inside the project directory only, because a cloned repository could otherwise overwrite files anywhere on the machine", field, p).
				WithHint("write the path relative to the directory of sqletch.yaml; a path that starts with a capture becomes absolute where the capture matches no directory")}
		case absoluteWarns:
			return []diagnostics.Diagnostic{diagnostics.Warnf(diagnostics.CodePathEscape, span,
				"%s %q is an absolute path: sqletch will write outside the project directory", field, p).
				WithHint("prefer a project-relative path so generated output stays inside the repository")}
		}
		return nil
	}
	resolved := filepath.Clean(filepath.Join(c.Dir, filepath.FromSlash(p)))
	rel, err := filepath.Rel(c.Dir, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return []diagnostics.Diagnostic{diagnostics.Errorf(diagnostics.CodePathEscape, span,
			"%s %q escapes the project directory (resolves to %q): a relative path climbing out with `..` is refused because a cloned repository could otherwise redirect writes to arbitrary locations", field, p, resolved).
			WithHint("keep %s inside the project directory", field)}
	}
	if how, outside := resolvesOutsideRoot(c.Dir, resolved); outside {
		return []diagnostics.Diagnostic{diagnostics.Errorf(diagnostics.CodePathEscape, span,
			"%s %q %s: a cloned repository could otherwise commit a directory symlink to redirect writes to arbitrary locations", field, p, how).
			WithHint("keep %s inside the project directory and remove any symlinked components", field)}
	}
	return nil
}

// NullOverridesFor collects the per-column nullability overrides of
// one query.
func (c Config) NullOverridesFor(query string) map[string]bool {
	var out map[string]bool
	for _, o := range c.Overrides {
		if o.Query == query && o.Nullable != nil {
			if out == nil {
				out = map[string]bool{}
			}
			out[o.Column] = *o.Nullable
		}
	}
	return out
}
