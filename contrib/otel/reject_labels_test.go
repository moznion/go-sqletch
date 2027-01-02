package otelsqletch

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/moznion/go-sqletch/runtime"
)

// rejectSentinels is every exported runtime sentinel a refused call can
// hand to ObserveReject.
var rejectSentinels = map[string]error{
	"ErrChooseRequired":   runtime.ErrChooseRequired,
	"ErrOrderKey":         runtime.ErrOrderKey,
	"ErrFilterRequired":   runtime.ErrFilterRequired,
	"ErrTreeTooLarge":     runtime.ErrTreeTooLarge,
	"ErrTreePredicate":    runtime.ErrTreePredicate,
	"ErrTreeArity":        runtime.ErrTreeArity,
	"ErrTreeEmptyOr":      runtime.ErrTreeEmptyOr,
	"ErrShapeKeyLimit":    runtime.ErrShapeKeyLimit,
	"ErrShapeNotExpanded": runtime.ErrShapeNotExpanded,
	"ErrNoCipher":         runtime.ErrNoCipher,
	"ErrRecordValue":      runtime.ErrRecordValue,
}

// notRejections are returned by the Explain methods and CheckSQLMode,
// which report nothing to the observer, and by a failed decryption, which
// is reported as a failed execution.
var notRejections = []string{"ErrExplainNoTx", "ErrExplainRollback", "ErrExplainRollbackAbandoned", "ErrExplainUnsupported", "ErrMySQLSQLMode", "ErrStoredNull"}

// runtimeDir is the runtime package this module builds against (the
// replace directive in go.mod).
const runtimeDir = "../../runtime"

// runtimeErrSentinels lists the exported package-level Err variables of
// package runtime, read from its sources so a sentinel added there is
// seen without this file being touched.
func runtimeErrSentinels(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		t.Fatalf("reading package runtime at %s: %v", runtimeDir, err)
	}
	var names []string
	parsed := 0
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(runtimeDir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		if f.Name.Name != "runtime" {
			t.Fatalf("%s declares package %s, want runtime", e.Name(), f.Name.Name)
		}
		parsed++
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				for _, n := range spec.(*ast.ValueSpec).Names {
					if strings.HasPrefix(n.Name, "Err") && n.IsExported() {
						names = append(names, n.Name)
					}
				}
			}
		}
	}
	if parsed == 0 {
		t.Fatalf("no Go source of package runtime at %s", runtimeDir)
	}
	sort.Strings(names)
	return names
}

// snakeLabel is the label a sentinel's name stands for: ErrTreeArity is
// tree_arity.
func snakeLabel(name string) string {
	var b strings.Builder
	for i, r := range strings.TrimPrefix(name, "Err") {
		if unicode.IsUpper(r) && i > 0 {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// Every sentinel a refused call can carry has a label of its own, named
// after it. A sentinel added to package runtime fails here until it is
// classified.
func TestRejectName_EveryRuntimeSentinelHasItsOwnLabel(t *testing.T) {
	declared := runtimeErrSentinels(t)
	var placed []string
	for name := range rejectSentinels {
		placed = append(placed, name)
	}
	placed = append(placed, notRejections...)
	sort.Strings(placed)
	if !slices.Equal(declared, placed) {
		t.Fatalf("exported Err sentinels of package runtime and their classification differ:\ndeclared   %v\nclassified %v", declared, placed)
	}

	seen := map[string]string{}
	for _, name := range declared {
		sentinel, ok := rejectSentinels[name]
		if !ok {
			continue
		}
		want := snakeLabel(name)
		for what, err := range map[string]error{
			"bare":    sentinel,
			"wrapped": fmt.Errorf("gen: FilterUsers: %w", fmt.Errorf("%w: detail", sentinel)),
		} {
			if got := rejectName(err); got != want {
				t.Errorf("rejectName(%s %s) = %q, want %q", what, name, got, want)
			}
		}
		if prev, dup := seen[want]; dup {
			t.Errorf("%s and %s share the label %q", prev, name, want)
		}
		seen[want] = name
	}
	if _, taken := seen["other"]; taken {
		t.Error("a sentinel is labeled \"other\", the label of unclassified errors")
	}
	if got := rejectName(context.Canceled); got != "other" {
		t.Errorf("an unknown error is labeled %q, want \"other\"", got)
	}
}

// A leaf with the wrong argument count, refused by the real composer,
// is counted and traced as tree_arity.
func TestRejectTreeArity_MetricAndSpanEvent(t *testing.T) {
	frags := []runtime.Frag{
		{Kind: runtime.Skel, Text: "SELECT id FROM t WHERE TRUE AND "},
		{Kind: runtime.FilterTree, Cases: []runtime.Case{
			{Text: "a = :one", ParamSpans: []runtime.Span{{Start: 4, End: 8}}, ParamIdx: []int16{0}},
		}},
	}
	_, _, err := runtime.ComposeTree(frags, runtime.ShapeKey{}, runtime.NewLeaf(0), runtime.DefaultTreeCaps)
	if err == nil {
		t.Fatal("fixture: a leaf without its argument must be refused")
	}

	reader, b, _ := setup(t)
	rec := tracetest.NewSpanRecorder()
	// The sampler is set here: the SDK otherwise takes it from
	// OTEL_TRACES_SAMPLER, and always_off records no span.
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	ctx, span := tp.Tracer("test").Start(context.Background(), "handler")
	TraceObserver{Next: b}.ObserveReject(ctx, "Q", err)
	span.End()

	rejects := sumPoints(t, collect(t, reader)["sqletch.reject.count"])
	if len(rejects) != 1 || rejects[0].Value != 1 {
		t.Fatalf("reject.count datapoints: %+v", rejects)
	}
	if e, _ := attrString(rejects[0].Attributes, "error"); e != "tree_arity" {
		t.Errorf("reject.count error label: %q, want tree_arity", e)
	}

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("recorded spans: %d, want 1", len(spans))
	}
	events := spans[0].Events()
	if len(events) != 1 || events[0].Name != "sqletch.reject" {
		t.Fatalf("span events: %+v", events)
	}
	got := ""
	for _, kv := range events[0].Attributes {
		if kv.Key == "sqletch.reject_error" {
			got = kv.Value.AsString()
		}
	}
	if got != "tree_arity" {
		t.Errorf("span event sqletch.reject_error: %q, want tree_arity", got)
	}
}
