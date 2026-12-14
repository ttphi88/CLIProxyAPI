package api

// Phi's fork: weekly spend limits at the server: a graceful stop ends the
// Responses WebSockets before the spend meter's final save, so a turn in
// flight at the stop is charged, and the client usage endpoints.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// heldTurnExecutor streams one turn that finishes only when release closes:
// it publishes the turn's usage, sends before (when set), then completes it.
type heldTurnExecutor struct {
	started, release chan struct{}
	before           []byte
}

func (e *heldTurnExecutor) Identifier() string { return "codex" }
func (e *heldTurnExecutor) Execute(context.Context, *auth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}
func (e *heldTurnExecutor) ExecuteStream(ctx context.Context, _ *auth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk, 1)
	go func() {
		defer close(chunks)
		close(e.started)
		<-e.release
		coreusage.PublishRecord(ctx, coreusage.Record{Model: "stop-model", Provider: "codex", RequestedAt: time.Now(),
			Detail: coreusage.Detail{InputTokens: 1000, OutputTokens: 500, TotalTokens: 1500}})
		if len(e.before) > 0 {
			chunks <- coreexecutor.StreamChunk{Payload: e.before}
		}
		chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.completed","response":{"id":"r1","output":[]}}`)}
	}()
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}
func (e *heldTurnExecutor) Refresh(_ context.Context, a *auth.Auth) (*auth.Auth, error) {
	return a, nil
}
func (e *heldTurnExecutor) CountTokens(context.Context, *auth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}
func (e *heldTurnExecutor) HttpRequest(context.Context, *auth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not used")
}

// stopServer is a key-policy server with a priced "stop-model" on one Codex
// account served over a real listener, and a dial for the owner key's socket.
func stopServer(t *testing.T, shutdownSeconds int) (*Server, string, *heldTurnExecutor, func() *websocket.Conn) {
	t.Helper()
	s, policyPath := newKeyPolicyServer(t, `{"schema":1,"keys":{}}`)
	s.getConfig().ShutdownTimeoutSeconds = shutdownSeconds
	if rec := manage(s, http.MethodPut, "/v0/management/key-policies/prices",
		`{"version":"v1","models":{"stop-model":{"usd_per_1m":{"input":1,"output":2,"cache_read":0,"cache_write":0}}}}`); rec.Code != http.StatusOK {
		t.Fatalf("push prices: %d %s", rec.Code, rec.Body)
	}
	exec := &heldTurnExecutor{started: make(chan struct{}), release: make(chan struct{})}
	s.handlers.AuthManager.RegisterExecutor(exec)
	a := &auth.Auth{ID: "stop-auth", Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"websockets": "true"}}
	if _, err := s.handlers.AuthManager.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "stop-model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	front := httptest.NewServer(s.engine)
	t.Cleanup(front.Close)
	dial := func() *websocket.Conn {
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(front.URL, "http")+"/v1/responses", http.Header{"Authorization": []string{"Bearer " + kpOwnerKey}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		return conn
	}
	return s, policyPath, exec, dial
}

func savedSpend(t *testing.T, policyPath string) keyspend.Micros {
	t.Helper()
	meter, err := keyspend.Open(filepath.Join(filepath.Dir(policyPath), keyspend.File))
	if err != nil {
		t.Fatal(err)
	}
	return meter.Windows(time.Now())[string(keypolicy.HashKey(kpOwnerKey))][keyspend.Weekly].Spent
}

func TestGracefulStopChargesAWebsocketTurnInFlight(t *testing.T) {
	s, policyPath, exec, dial := stopServer(t, 10)
	conn := dial()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"stop-model","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	<-exec.started
	// A probe session sees the drain begin, so the turn ends only after Stop started.
	draining, leaveProbe := s.handlers.Websockets.Track(func(error) {})
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(context.Background()) }()
	<-draining
	close(exec.release)
	leaveProbe()
	if _, msg, err := conn.ReadMessage(); err != nil || !strings.Contains(string(msg), "response.completed") {
		t.Fatalf("the turn in flight: %s (%v), want response.completed", msg, err)
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Fatalf("after the turn: %v, want close 1001", err)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return")
	}
	if spent := savedSpend(t, policyPath); spent != 2000 {
		t.Fatalf("saved spend %d, want 2000 for the turn the client received", spent)
	}
}

// An idle socket closes as soon as the stop begins; Stop doesn't wait out its budget.
func TestGracefulStopClosesAnIdleWebsocketAtOnce(t *testing.T) {
	s, _, _, dial := stopServer(t, 3600)
	conn := dial()
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(context.Background()) }()
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Fatalf("idle socket: %v, want close 1001", err)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop waited on an idle socket")
	}
}

// With no budget left, a socket still running a turn is ended and Stop
// returns; the client sees its socket close while the turn is still held.
func TestGracefulStopEndsATurnPastTheBudget(t *testing.T) {
	s, _, exec, dial := stopServer(t, 0)
	t.Cleanup(func() { close(exec.release) })
	conn := dial()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"stop-model","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	<-exec.started
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(context.Background()) }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop waited on a turn past its budget")
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, msg, err := conn.ReadMessage()
		var netErr interface{ Timeout() bool }
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatal("the socket of a turn past its budget is still open after Stop returned")
		}
		if err != nil {
			break
		}
		t.Logf("before the close: %s", msg)
	}
}

// A handler blocked writing to a client that doesn't read is released at
// the budget: Stop returns before the client closes (review r2, A7).
func TestGracefulStopReleasesAWriteBlockedOnTheClient(t *testing.T) {
	s, _, exec, dial := stopServer(t, 1)
	exec.before = []byte(`{"type":"response.output_text.delta","delta":"` + strings.Repeat("x", 16<<20) + `"}`)
	conn := dial()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"stop-model","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	<-exec.started
	close(exec.release)
	if _, _, err := conn.NextReader(); err != nil { // the delta's first bytes, left unread
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(context.Background()) }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		_ = conn.Close()
		t.Fatalf("Stop with a 1 s budget still waiting after 4 s, returned only after the client closed: %v", <-stopped)
	}
}

// A capped key whose spend CPA can't count gets 503 key_spend_unavailable from
// its usage endpoints, as its calls do; a key without a limit still gets its
// null windows.
func TestUsageEndpointsReportAnUnavailableMeter(t *testing.T) {
	s, _ := newKeyPolicyServer(t, `{"schema":1,"keys":{}}`)
	capped := keypolicy.Policy{Models: keypolicy.ModelRule{Mode: keypolicy.ModelsAll}, WeeklyLimit: &keypolicy.WeeklyLimit{USD: 5}}
	if _, err := s.keyPolicyStore.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey(kpOwnerKey)}, capped, 0); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, field string }{
		{"/backend-api/wham/usage", "error.code"},
		{"/api/oauth/usage", "error.type"},
	} {
		rec := serve(s, http.MethodGet, tc.path, kpOwnerKey, "")
		want := map[string]string{"error.code": "key_spend_unavailable", "error.type": "api_error"}[tc.field]
		if rec.Code != http.StatusServiceUnavailable || ojson.GetBytesNoCopy(rec.Body.Bytes(), tc.field).String() != want {
			t.Errorf("capped key without a price book, %s: %d %s, want 503 with %s %s", tc.path, rec.Code, rec.Body, tc.field, want)
		}
		if rec = serve(s, http.MethodGet, tc.path, kpGuestKey, ""); rec.Code != http.StatusOK {
			t.Errorf("a key without a limit, %s: %d %s, want 200", tc.path, rec.Code, rec.Body)
		}
	}
}
