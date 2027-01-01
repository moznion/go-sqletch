package lsp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"runtime/pprof"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/template"
)

// fakeWS flags every occurrence of "BAD" in the checked content — just
// enough behavior to exercise the protocol without the real pipeline
// (the real-checker end-to-end test lives in internal/cli).
type fakeWS struct {
	files   map[string]*template.QueryFile
	sources map[string][]byte
}

func (f *fakeWS) Check(overlay map[string][]byte) (WorkspaceResult, error) {
	res := WorkspaceResult{
		Diags:   map[string][]diagnostics.Diagnostic{},
		Files:   f.files,
		Sources: map[string][]byte{},
	}
	if res.Files == nil {
		res.Files = map[string]*template.QueryFile{}
	}
	maps.Copy(res.Sources, f.sources)
	for p, src := range overlay {
		res.Sources[p] = src
		res.Diags[p] = nil
		if i := bytes.Index(src, []byte("BAD")); i >= 0 {
			res.Diags[p] = []diagnostics.Diagnostic{diagnostics.Errorf("SQLETCH999",
				diagnostics.Span{File: p, Start: i, End: i + 3}, "bad marker").WithHint("remove it")}
		}
	}
	return res, nil
}

// testClient drives a Server over in-memory pipes.
type testClient struct {
	t    *testing.T
	c    *conn
	done chan int
	next int
}

func startServer(t *testing.T, ws Workspace, initErr string) *testClient {
	t.Helper()
	clientToServer, serverIn := io.Pipe()
	serverOut, serverToClient := io.Pipe()
	done := make(chan int, 1)
	go func() { done <- Serve(clientToServer, serverToClient, ws, initErr, io.Discard) }()
	tc := &testClient{t: t, c: newConn(serverOut, serverIn), done: done}
	t.Cleanup(func() {
		_ = serverIn.Close()
		_ = serverOut.Close()
	})
	return tc
}

func (tc *testClient) notify(method string, params any) {
	tc.t.Helper()
	if err := tc.c.writeNotification(method, params); err != nil {
		tc.t.Fatal(err)
	}
}

// request sends a request and pumps messages until its response
// arrives; interleaved server notifications are returned too.
func (tc *testClient) request(method string, params any) (json.RawMessage, []*Message) {
	tc.t.Helper()
	tc.next++
	idBytes, _ := json.Marshal(tc.next)
	id := rawID(string(idBytes))
	if err := tc.c.writeRequest(id, method, params); err != nil {
		tc.t.Fatal(err)
	}
	var notes []*Message
	for {
		msg, err := tc.c.read()
		if err != nil {
			tc.t.Fatalf("awaiting %s response: %v", method, err)
		}
		if msg.ID != nil && string(*msg.ID) == string(idBytes) {
			if msg.Error != nil {
				tc.t.Fatalf("%s error: %+v", method, msg.Error)
			}
			return msg.Result, notes
		}
		notes = append(notes, msg)
	}
}

// ping is a request that changes nothing: a definition in a document the
// server does not know. Its response proves that the server serves and
// has handled every message before it; what those emitted is returned.
func (tc *testClient) ping() []*Message {
	tc.t.Helper()
	_, notes := tc.request("textDocument/definition", map[string]any{
		"textDocument": map[string]any{"uri": pathToURI("/no/such.sql")},
		"position":     map[string]any{"line": 0, "character": 0},
	})
	return notes
}

// readNotification reads the next server→client message.
func (tc *testClient) readNotification() *Message {
	tc.t.Helper()
	msg, err := tc.c.read()
	if err != nil {
		tc.t.Fatal(err)
	}
	return msg
}

func decodeParams[T any](t *testing.T, msg *Message) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(msg.Params, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func (tc *testClient) initialize() {
	tc.t.Helper()
	result, _ := tc.request("initialize", map[string]any{})
	var init InitializeResult
	if err := json.Unmarshal(result, &init); err != nil {
		tc.t.Fatal(err)
	}
	if init.Capabilities.TextDocumentSync != syncFull {
		tc.t.Errorf("sync = %d, want full", init.Capabilities.TextDocumentSync)
	}
	if !init.Capabilities.DefinitionProvider {
		tc.t.Error("definitionProvider must be on")
	}
	if init.Capabilities.PositionEncoding != "utf-16" {
		tc.t.Errorf("positionEncoding = %q", init.Capabilities.PositionEncoding)
	}
	tc.notify("initialized", map[string]any{})
}

func (tc *testClient) shutdownExit(wantCode int) {
	tc.t.Helper()
	tc.request("shutdown", nil)
	tc.notify("exit", nil)
	if code := <-tc.done; code != wantCode {
		tc.t.Errorf("exit code = %d, want %d", code, wantCode)
	}
}

func TestServer_DiagnosticsLifecycle(t *testing.T) {
	tc := startServer(t, &fakeWS{}, "")
	tc.initialize()

	uri := pathToURI("/ws/queries/q.sql")
	tc.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": uri, "languageId": "sql", "version": 1, "text": "xx BAD yy"},
	})
	msg := tc.readNotification()
	if msg.Method != "textDocument/publishDiagnostics" {
		t.Fatalf("expected publishDiagnostics, got %q", msg.Method)
	}
	pub := decodeParams[PublishDiagnosticsParams](t, msg)
	if pub.URI != uri || len(pub.Diagnostics) != 1 {
		t.Fatalf("publish = %+v", pub)
	}
	d := pub.Diagnostics[0]
	if d.Code != "SQLETCH999" || d.Source != "sqletch" || d.Severity != severityError {
		t.Errorf("diagnostic = %+v", d)
	}
	if d.Range.Start != (Position{0, 3}) || d.Range.End != (Position{0, 6}) {
		t.Errorf("range = %+v", d.Range)
	}
	if !strings.Contains(d.Message, "bad marker") || !strings.Contains(d.Message, "remove it") {
		t.Errorf("message must carry the hint: %q", d.Message)
	}

	// The fix must clear the published diagnostics.
	tc.notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": 2},
		"contentChanges": []map[string]any{{"text": "all good"}},
	})
	pub = decodeParams[PublishDiagnosticsParams](t, tc.readNotification())
	if pub.URI != uri || len(pub.Diagnostics) != 0 {
		t.Fatalf("fix must publish empty diagnostics: %+v", pub)
	}

	tc.shutdownExit(0)
}

// floodWS returns a fixed number of diagnostics for the opened file, to
// exercise the per-file publish cap.
type floodWS struct{ n int }

func (f *floodWS) Check(overlay map[string][]byte) (WorkspaceResult, error) {
	res := WorkspaceResult{
		Diags:   map[string][]diagnostics.Diagnostic{},
		Files:   map[string]*template.QueryFile{},
		Sources: map[string][]byte{},
	}
	for p, src := range overlay {
		res.Sources[p] = src
		ds := make([]diagnostics.Diagnostic, f.n)
		for i := range ds {
			ds[i] = diagnostics.Errorf("SQLETCH999",
				diagnostics.Span{File: p, Start: 0, End: 1}, "d%d", i)
		}
		res.Diags[p] = ds
	}
	return res, nil
}

// A pathological file with far more diagnostics than the publish cap must
// not produce an unbounded frame: the server sends at most the cap plus a
// single truncation-summary diagnostic.
func TestServer_DiagnosticPublishCap(t *testing.T) {
	over := maxPublishedDiagnostics + 137
	tc := startServer(t, &floodWS{n: over}, "")
	tc.initialize()

	uri := pathToURI("/ws/queries/flood.sql")
	tc.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": uri, "languageId": "sql", "version": 1, "text": "x"},
	})
	pub := decodeParams[PublishDiagnosticsParams](t, tc.readNotification())
	if len(pub.Diagnostics) != maxPublishedDiagnostics+1 {
		t.Fatalf("published %d diagnostics, want cap %d + 1 summary",
			len(pub.Diagnostics), maxPublishedDiagnostics)
	}
	summary := pub.Diagnostics[len(pub.Diagnostics)-1]
	if !strings.Contains(summary.Message, "suppressed") {
		t.Errorf("last diagnostic must be the truncation summary: %q", summary.Message)
	}
	tc.shutdownExit(0)
}

// writeRawBody frames a verbatim body, bypassing Marshal, so tests can
// send byte sequences a well-formed client never produces.
func (tc *testClient) writeRawBody(body string) {
	tc.t.Helper()
	if _, err := fmt.Fprintf(tc.c.w, "Content-Length: %d\r\n\r\n%s", len(body), body); err != nil {
		tc.t.Fatal(err)
	}
}

func TestServer_MalformedBodyParseErrorAndContinue(t *testing.T) {
	tc := startServer(t, &fakeWS{}, "")
	tc.initialize()
	tc.writeRawBody(`{"jsonrpc":"2.0","id":9,"method":"m","method":"m"}`)
	msg := tc.readNotification()
	if msg.Error == nil || msg.Error.Code != codeParseError {
		t.Fatalf("want a %d parse-error response, got %+v", codeParseError, msg)
	}
	// The frame boundary was intact, so the server must keep serving.
	tc.shutdownExit(0)
}

func TestServer_GarbageParamsDroppedNotFatal(t *testing.T) {
	tc := startServer(t, &fakeWS{}, "")
	tc.initialize()
	// Wrong-shaped params on a notification are logged and dropped.
	tc.notify("textDocument/didOpen", map[string]any{"textDocument": 42})
	tc.shutdownExit(0)
}

func TestServer_UnknownMethodAndExitWithoutShutdown(t *testing.T) {
	tc := startServer(t, &fakeWS{}, "")
	tc.initialize()
	tc.next++
	idBytes, _ := json.Marshal(tc.next)
	if err := tc.c.writeRequest(rawID(string(idBytes)), "workspace/nope", nil); err != nil {
		t.Fatal(err)
	}
	msg := tc.readNotification()
	if msg.Error == nil || msg.Error.Code != codeMethodNotFound {
		t.Fatalf("want MethodNotFound, got %+v", msg)
	}
	tc.notify("exit", nil)
	if code := <-tc.done; code != 1 {
		t.Errorf("exit without shutdown must return 1, got %d", code)
	}
}

func TestServer_DegradedConfigFailure(t *testing.T) {
	tc := startServer(t, nil, "sqletch.yaml: dialect is required")
	result, _ := tc.request("initialize", map[string]any{})
	if len(result) == 0 {
		t.Fatal("degraded server must still answer initialize")
	}
	tc.notify("initialized", map[string]any{})
	msg := tc.readNotification()
	if msg.Method != "window/showMessage" {
		t.Fatalf("expected showMessage, got %q", msg.Method)
	}
	sm := decodeParams[ShowMessageParams](t, msg)
	if sm.Type != messageError || !strings.Contains(sm.Message, "dialect is required") {
		t.Errorf("showMessage = %+v", sm)
	}
	// Documents are accepted but produce nothing.
	tc.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": pathToURI("/x.sql"), "languageId": "sql", "version": 1, "text": "BAD"},
	})
	tc.shutdownExit(0)
}

// crashWS models an analysis stack (scanner, policy weaver, rules,
// pg_query cgo bindings) that crashes on a hostile buffer. Content
// containing "PANIC" panics from Check itself (the notification path:
// didOpen/didChange → check → Check). Any other content is checked
// cleanly but its snapshot exposes a nil *QueryTemplate, so a subsequent
// textDocument/definition request panics deep inside request handling
// (definitionAt ranges over Queries). One workspace thus drives both a
// notification-path panic and a request-path panic.
type crashWS struct{}

func (crashWS) Check(overlay map[string][]byte) (WorkspaceResult, error) {
	res := WorkspaceResult{
		Diags:   map[string][]diagnostics.Diagnostic{},
		Files:   map[string]*template.QueryFile{},
		Sources: map[string][]byte{},
	}
	for p, src := range overlay {
		if bytes.Contains(src, []byte("PANIC")) {
			panic("boom: analysis exploded on a hostile buffer")
		}
		res.Sources[p] = src
		// A nil query in the snapshot makes definitionAt dereference a
		// nil *QueryTemplate — a panic reached only on the request path.
		res.Files[p] = &template.QueryFile{Queries: []*template.QueryTemplate{nil}}
	}
	return res, nil
}

// A panic in message handling — here in the injected checker, standing in
// for the scanner/weaver/rules/pg_query stack — must never kill the
// server or corrupt the connection framing. Editors auto-restart their
// LSP server, so a fatal panic replaying the same hostile buffer becomes
// a persistent restart loop. The server must catch it per message:
// swallow it for a notification (no reply exists), answer a -32603
// internal error for a request, and keep serving subsequent messages.
func TestServer_PanicIsolation(t *testing.T) {
	tc := startServer(t, crashWS{}, "")
	tc.initialize()

	// Open a clean doc: the snapshot now holds the crafted nil-query
	// file for this path (one publishDiagnostics notification).
	uri := pathToURI("/ws/queries/q.sql")
	tc.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": uri, "languageId": "sql", "version": 1, "text": "select 1"},
	})
	tc.readNotification() // publishDiagnostics for the opened doc

	// Request path: a textDocument/definition over that doc panics inside
	// definitionAt (nil *QueryTemplate). It must be answered with a
	// -32603 internal error, not hang or close the connection.
	tc.next++
	idBytes, _ := json.Marshal(tc.next)
	if err := tc.c.writeRequest(rawID(string(idBytes)), "textDocument/definition", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     map[string]any{"line": 0, "character": 0},
	}); err != nil {
		t.Fatal(err)
	}
	// Pump until this request's response arrives (skip any interleaved
	// notification). It must be a -32603 internal error.
	var resp *Message
	for {
		msg := tc.readNotification()
		if msg.ID != nil && string(*msg.ID) == string(idBytes) {
			resp = msg
			break
		}
	}
	if resp.Error == nil || resp.Error.Code != codeInternalError {
		t.Fatalf("panicking request must answer a %d internal error, got %+v", codeInternalError, resp)
	}

	// The server survived the request-path panic: a well-formed follow-up
	// request is still served.
	tc.ping()

	// Notification path: didChange the doc to a buffer whose analysis
	// panics (check → Check → panic). A notification has no reply, so it
	// is swallowed rather than answered. The run loop must survive.
	tc.notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": 2},
		"contentChanges": []map[string]any{{"text": "PANIC here"}},
	})
	tc.ping()
	tc.shutdownExit(0)
}

// A non-panicking request keeps its normal behavior: the recover must not
// swallow ordinary error returns or otherwise alter a clean path. An
// unknown method still yields MethodNotFound, not the internal-error code.
func TestServer_RecoverDoesNotAlterCleanPaths(t *testing.T) {
	tc := startServer(t, &fakeWS{}, "")
	tc.initialize()
	tc.next++
	idBytes, _ := json.Marshal(tc.next)
	if err := tc.c.writeRequest(rawID(string(idBytes)), "workspace/nope", nil); err != nil {
		t.Fatal(err)
	}
	msg := tc.readNotification()
	if msg.Error == nil || msg.Error.Code != codeMethodNotFound {
		t.Fatalf("clean unknown-method path must stay MethodNotFound, got %+v", msg)
	}
	tc.shutdownExit(0)
}

// assertNoGoroutineLeaks pins the server's exit paths with the
// runtime's goroutine-leak profile (stable since Go 1.27): collecting
// it runs a GC reachability analysis, so a Serve goroutine still
// blocked on an unreachable primitive is reported here, not just as a
// hung test elsewhere.
func assertNoGoroutineLeaks(t *testing.T) {
	t.Helper()
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutineleak").WriteTo(&buf, 1); err != nil {
		t.Fatal(err)
	}
	first, _, _ := strings.Cut(buf.String(), "\n")
	if !strings.HasSuffix(first, "total 0") {
		t.Errorf("goroutine leak profile:\n%s", buf.String())
	}
}

func TestServer_ExitPathsLeakNoGoroutines(t *testing.T) {
	// Orderly lifecycle: initialize → didOpen → shutdown → exit.
	tc := startServer(t, &fakeWS{}, "")
	tc.initialize()
	tc.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": pathToURI("/ws/q.sql"), "languageId": "sql", "version": 1, "text": "ok"},
	})
	tc.readNotification()
	tc.shutdownExit(0)

	// Abrupt disconnect: the client vanishes without shutdown (editor
	// crash); Serve must return on the transport error, not block.
	clientToServer, serverIn := io.Pipe()
	_, serverToClient := io.Pipe()
	done := make(chan int, 1)
	go func() { done <- Serve(clientToServer, serverToClient, &fakeWS{}, "", io.Discard) }()
	_ = serverIn.Close()
	if code := <-done; code != 1 {
		t.Errorf("abrupt disconnect must exit 1, got %d", code)
	}

	assertNoGoroutineLeaks(t)
}

const defTemplate = `-- name: FindT :many
-- @param min: int8
SELECT t.id FROM t WHERE TRUE AND t.score > :min AND t.x = :x;
`

func TestServer_Definition(t *testing.T) {
	path := "/ws/queries/def.sql"
	src := []byte(defTemplate)
	file, diags := template.NewScanner(postgres.Profile{}).ScanFile(path, src)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("scan: %v", diags)
	}
	q := file.Queries[0]
	minOcc := q.Params["min"].Occurrences[0].Span
	xOcc := q.Params["x"].Occurrences[0].Span
	hint, ok := q.TypeHints["min"]
	if !ok {
		t.Fatal("scanner must record the @param hint")
	}

	ws := &fakeWS{
		files:   map[string]*template.QueryFile{path: file},
		sources: map[string][]byte{path: src},
	}
	tc := startServer(t, ws, "")
	tc.initialize()
	uri := pathToURI(path)
	tc.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": uri, "languageId": "sql", "version": 1, "text": defTemplate},
	})
	tc.readNotification() // publish for the opened doc

	def := func(off int) json.RawMessage {
		t.Helper()
		pos := offsetToPosition(src, off)
		result, _ := tc.request("textDocument/definition", map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     map[string]any{"line": pos.Line, "character": pos.Character},
		})
		return result
	}
	decodeLoc := func(raw json.RawMessage) Location {
		t.Helper()
		var loc Location
		if err := json.Unmarshal(raw, &loc); err != nil {
			t.Fatalf("definition result %s: %v", raw, err)
		}
		return loc
	}

	// A :min occurrence resolves to its -- @param annotation.
	loc := decodeLoc(def(minOcc.Start + 1))
	if loc.URI != uri || loc.Range != spanToRange(src, hint.Span.Start, hint.Span.End) {
		t.Errorf("min occurrence → %+v, want the @param hint", loc)
	}
	// The annotation resolves to the first occurrence.
	loc = decodeLoc(def(hint.Span.Start + 1))
	if loc.Range != spanToRange(src, minOcc.Start, minOcc.End) {
		t.Errorf("hint → %+v, want the first occurrence", loc)
	}
	// A param without annotation resolves to its first occurrence.
	loc = decodeLoc(def(xOcc.Start + 1))
	if loc.Range != spanToRange(src, xOcc.Start, xOcc.End) {
		t.Errorf("x occurrence → %+v, want itself", loc)
	}
	// Anywhere else: null.
	if raw := def(0); string(raw) != "null" {
		t.Errorf("miss must be null, got %s", raw)
	}
	tc.shutdownExit(0)
}
