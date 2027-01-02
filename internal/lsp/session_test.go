package lsp

import (
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// requestErr sends a request and returns the error it is answered with
// (0: a result).
func (tc *testClient) requestErr(method string, params any) int {
	tc.t.Helper()
	tc.next++
	idBytes, _ := json.Marshal(tc.next)
	if err := tc.c.writeRequest(rawID(string(idBytes)), method, params); err != nil {
		tc.t.Fatal(err)
	}
	msg := tc.readNotification()
	if msg.ID == nil || string(*msg.ID) != string(idBytes) {
		tc.t.Fatalf("%s: the next message is %q, want the response", method, msg.Method)
	}
	if msg.Error == nil {
		return 0
	}
	return msg.Error.Code
}

func docOpen(path, text string) map[string]any {
	return map[string]any{"textDocument": map[string]any{"uri": pathToURI(path), "languageId": "sql", "version": 1, "text": text}}
}

func docRef(path string) map[string]any {
	return map[string]any{"textDocument": map[string]any{"uri": pathToURI(path)}}
}

// gatedWS counts checks and has results only while open is set. Outside
// that, a check that should not run publishes nothing, so it shows in
// the count and does not block the synchronous pipe.
type gatedWS struct {
	countingWS
	open atomic.Bool
}

func (g *gatedWS) Check(overlay map[string][]byte) (WorkspaceResult, error) {
	res, err := g.countingWS.Check(overlay)
	if !g.open.Load() {
		return WorkspaceResult{}, errors.New("no check is expected now")
	}
	return res, err
}

// Nothing is analyzed before initialize or after shutdown: a request is
// answered with the protocol's error, a notification is dropped.
func TestServer_SessionOrder(t *testing.T) {
	ws := &gatedWS{}
	tc := startServer(t, ws, "")
	definition := map[string]any{
		"textDocument": map[string]any{"uri": pathToURI("/ws/q.sql")},
		"position":     map[string]any{"line": 0, "character": 0},
	}
	documents := func() {
		t.Helper()
		tc.notify("textDocument/didOpen", docOpen("/ws/q.sql", "BAD"))
		tc.notify("textDocument/didSave", docRef("/ws/q.sql"))
		tc.notify("textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": pathToURI("/ws/q.sql"), "version": 2},
			"contentChanges": []map[string]any{{"text": "BAD"}},
		})
		tc.notify("textDocument/didClose", docRef("/ws/q.sql"))
	}

	documents()
	for _, method := range []string{"textDocument/definition", "shutdown", "workspace/nope"} {
		if code := tc.requestErr(method, definition); code != codeServerNotInitialized {
			t.Errorf("%s before initialize: error %d, want %d", method, code, codeServerNotInitialized)
		}
	}
	tc.notify("initialize", map[string]any{}) // no id: no initialization
	if code := tc.requestErr("textDocument/definition", definition); code != codeServerNotInitialized {
		t.Errorf("an initialize without an id opened the session (error %d)", code)
	}
	if n := ws.checks.Load(); n != 0 {
		t.Errorf("%d checks ran before initialize", n)
	}

	tc.initialize()
	if code := tc.requestErr("initialize", map[string]any{}); code != codeInvalidRequest {
		t.Errorf("second initialize: error %d, want %d", code, codeInvalidRequest)
	}
	tc.notify("shutdown", nil) // no id: the session goes on
	// The session works, and nothing of the early messages was kept.
	ws.open.Store(true)
	tc.notify("textDocument/didOpen", docOpen("/ws/other.sql", "BAD"))
	if p := tc.readPublishes(1)[0]; p.URI != pathToURI("/ws/other.sql") || len(p.Diagnostics) != 1 {
		t.Errorf("first publish = %+v, want the one document opened in the session", p)
	}

	if code := tc.requestErr("shutdown", nil); code != 0 {
		t.Fatalf("shutdown: error %d", code)
	}
	ws.open.Store(false)
	before := ws.checks.Load()
	documents()
	for _, method := range []string{"textDocument/definition", "initialize", "shutdown"} {
		if code := tc.requestErr(method, definition); code != codeInvalidRequest {
			t.Errorf("%s after shutdown: error %d, want %d", method, code, codeInvalidRequest)
		}
	}
	if n := ws.checks.Load() - before; n != 0 {
		t.Errorf("%d checks ran after shutdown", n)
	}
	tc.notify("exit", nil)
	if code := <-tc.done; code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
}

// A document notification works between the initialize response and the
// initialized notification, and exit ends the process in every state.
func TestServer_SessionLenience(t *testing.T) {
	tc := startServer(t, &fakeWS{}, "")
	tc.request("initialize", map[string]any{})
	tc.notify("textDocument/didOpen", docOpen("/ws/q.sql", "BAD"))
	tc.readPublishes(1)
	tc.shutdownExit(0)

	tc = startServer(t, &fakeWS{}, "")
	tc.notify("exit", nil)
	if code := <-tc.done; code != 1 {
		t.Errorf("exit before initialize: code %d, want 1", code)
	}
}

// The start-up error is shown once, however often initialized arrives.
func TestServer_StartupErrorShownOnce(t *testing.T) {
	tc := startServer(t, nil, "broken config")
	tc.initialize()
	if m := tc.readNotification(); m.Method != "window/showMessage" {
		t.Fatalf("got %q, want the start-up error", m.Method)
	}
	again := make(chan struct{})
	go func() { // the pipe is synchronous: a second message would block the writer
		defer close(again)
		tc.notify("initialized", map[string]any{})
		tc.notify("$/setTrace", map[string]any{})
	}()
	select {
	case <-again:
	case <-time.After(5 * time.Second):
		t.Fatal("the second initialized was answered with a message")
	}
	tc.shutdownExit(0)
}

// A document that is opened again has the new text; one that is closed
// without being open costs no check.
func TestServer_ReopenAndStrayClose(t *testing.T) {
	ws := &countingWS{}
	tc := startServer(t, ws, "")
	tc.initialize()
	tc.notify("textDocument/didClose", docRef("/ws/q.sql"))
	tc.notify("textDocument/didOpen", docOpen("/ws/q.sql", "BAD"))
	if p := tc.readPublishes(1)[0]; len(p.Diagnostics) != 1 {
		t.Errorf("publish = %+v, want one diagnostic", p)
	}
	tc.notify("textDocument/didOpen", docOpen("/ws/q.sql", "fixed"))
	if p := tc.readPublishes(1)[0]; len(p.Diagnostics) != 0 {
		t.Errorf("publish after the second didOpen = %+v, want the new text checked", p)
	}
	if n := ws.checks.Load(); n != 2 {
		t.Errorf("%d checks, want 2: the stray didClose is none", n)
	}
	tc.notify("textDocument/didClose", docRef("/ws/q.sql"))
	tc.notify("textDocument/didClose", docRef("/ws/q.sql"))
	tc.shutdownExit(0)
	if n := ws.checks.Load(); n != 3 {
		t.Errorf("%d checks, want 3: the second didClose is none", n)
	}
}
