package openai

// Phi's fork: tests for the idle close of Responses WebSockets
// (CPA_RESPONSES_WS_IDLE_TIMEOUT), driven through a real socket.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// idleCloseTolerance absorbs the scheduling gap between the client reading
// response.completed and the server's loop starting to wait again.
const idleCloseTolerance = 50 * time.Millisecond

// idleCloseExecutor answers every turn with response.completed after delay.
type idleCloseExecutor struct {
	delay time.Duration
}

func (*idleCloseExecutor) Identifier() string { return "idle-close-provider" }

func (*idleCloseExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *idleCloseExecutor) ExecuteStream(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk, 1)
	go func() {
		defer close(chunks)
		timer := time.NewTimer(e.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return
		}
		chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.completed","response":{"id":"resp-idle","output":[{"type":"message","id":"out-idle"}]}}`)}
	}()
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (*idleCloseExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (*idleCloseExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (*idleCloseExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

// setIdleCloseEnv sets (or with unset, removes) CPA_RESPONSES_WS_IDLE_TIMEOUT
// and loads it the way startup does. Sockets opened afterwards use it.
func setIdleCloseEnv(t *testing.T, value string, unset bool) {
	t.Helper()
	previous := responsesWebsocketIdleTimeout.Load()
	t.Cleanup(func() { responsesWebsocketIdleTimeout.Store(previous) })
	t.Setenv(responsesWebsocketIdleTimeoutEnv, value)
	if unset {
		if errUnset := os.Unsetenv(responsesWebsocketIdleTimeoutEnv); errUnset != nil {
			t.Fatal(errUnset)
		}
	}
	loadResponsesWebsocketIdleTimeout()
}

// startIdleCloseServer serves /v1/responses with an upstream that answers
// after delay and returns the model name and the WebSocket URL.
func startIdleCloseServer(t *testing.T, delay time.Duration) (string, string) {
	t.Helper()
	return startIdleCloseServerWithConfig(t, delay, &sdkconfig.SDKConfig{})
}

func startIdleCloseServerWithConfig(t *testing.T, delay time.Duration, cfg *sdkconfig.SDKConfig) (string, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	executor := &idleCloseExecutor{delay: delay}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	authID := "idle-close-auth-" + strings.ReplaceAll(t.Name(), "/", "-")
	model := "idle-close-model-" + strings.ReplaceAll(t.Name(), "/", "-")
	auth := &coreauth.Auth{ID: authID, Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, executor.Identifier(), []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })

	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(cfg, manager))
	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return model, "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
}

func dialIdleClose(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	conn, _, errDial := websocket.DefaultDialer.Dial(url, nil)
	if errDial != nil {
		t.Fatalf("dial: %v", errDial)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// runIdleCloseTurn sends one response.create and reads until response.completed.
// It fails on any close or error frame, so a turn closed early is caught.
func runIdleCloseTurn(conn *websocket.Conn, model string, n int) error {
	if errWrite := writeIdleCloseTurn(conn, model, n); errWrite != nil {
		return errWrite
	}
	return readIdleCloseTurn(conn, n)
}

func writeIdleCloseTurn(conn *websocket.Conn, model string, n int) error {
	request := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"turn %d"}]}]}`, model, n)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(request)); errWrite != nil {
		return fmt.Errorf("turn %d: write: %w", n, errWrite)
	}
	return nil
}

// readIdleCloseTurn reads until response.completed; a close or error event fails it.
func readIdleCloseTurn(conn *websocket.Conn, n int) error {
	if errDeadline := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); errDeadline != nil {
		return errDeadline
	}
	for {
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			return fmt.Errorf("turn %d: read: %w", n, errRead)
		}
		switch ojson.GetBytesNoCopy(payload, "type").String() {
		case wsEventTypeCompleted:
			return nil
		case wsEventTypeError:
			return fmt.Errorf("turn %d: error event %s", n, payload)
		}
	}
}

// waitIdleClose reads until the socket closes and returns the close error and
// how long after since it arrived.
func waitIdleClose(t *testing.T, conn *websocket.Conn, since time.Time) (*websocket.CloseError, time.Duration) {
	t.Helper()
	if errDeadline := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); errDeadline != nil {
		t.Fatal(errDeadline)
	}
	for {
		_, payload, errRead := conn.ReadMessage()
		if errRead == nil {
			t.Fatalf("unexpected message while idle: %s", payload)
		}
		elapsed := time.Since(since)
		var closeErr *websocket.CloseError
		if !errors.As(errRead, &closeErr) {
			t.Fatalf("socket ended without a close frame after %s: %v", elapsed, errRead)
		}
		return closeErr, elapsed
	}
}

func assertIdleClose(t *testing.T, closeErr *websocket.CloseError, elapsed, timeout time.Duration) {
	t.Helper()
	if closeErr.Code != websocket.CloseNormalClosure || closeErr.Text != "idle timeout" {
		t.Fatalf("close = %d %q, want 1000 \"idle timeout\"", closeErr.Code, closeErr.Text)
	}
	if elapsed < timeout-idleCloseTolerance || elapsed > timeout+2*time.Second {
		t.Fatalf("close came %s after the turn, want between %s and %s", elapsed, timeout, timeout+2*time.Second)
	}
}

// A socket that finished a turn and stays silent is closed with 1000 "idle
// timeout" after the timeout, and within 2 s of it.
func TestResponsesWebsocketIdleCloseAfterSilence(t *testing.T) {
	setIdleCloseEnv(t, "1s", false)
	model, url := startIdleCloseServer(t, 0)
	conn := dialIdleClose(t, url)
	if errTurn := runIdleCloseTurn(conn, model, 1); errTurn != nil {
		t.Fatal(errTurn)
	}
	closeErr, elapsed := waitIdleClose(t, conn, time.Now())
	assertIdleClose(t, closeErr, elapsed, time.Second)
}

// A turn whose upstream takes longer than the timeout completes without a
// close; the close comes only the timeout after the turn ends.
func TestResponsesWebsocketIdleCloseNotDuringSlowTurn(t *testing.T) {
	setIdleCloseEnv(t, "1s", false)
	const delay = 2500 * time.Millisecond
	model, url := startIdleCloseServer(t, delay)
	conn := dialIdleClose(t, url)
	started := time.Now()
	if errTurn := runIdleCloseTurn(conn, model, 1); errTurn != nil {
		t.Fatalf("slow turn did not complete: %v", errTurn)
	}
	if took := time.Since(started); took < delay {
		t.Fatalf("turn took %s, want at least the upstream delay %s", took, delay)
	}
	closeErr, elapsed := waitIdleClose(t, conn, time.Now())
	assertIdleClose(t, closeErr, elapsed, time.Second)
}

// A client that sends a turn more often than the timeout keeps its socket
// open, and every turn completes.
func TestResponsesWebsocketIdleCloseBusyClientStaysOpen(t *testing.T) {
	setIdleCloseEnv(t, "1s", false)
	model, url := startIdleCloseServer(t, 0)
	conn := dialIdleClose(t, url)
	deadline := time.Now().Add(3 * time.Second)
	turns := 0
	for time.Now().Before(deadline) {
		turns++
		if errTurn := runIdleCloseTurn(conn, model, turns); errTurn != nil {
			t.Fatalf("after %d turns: %v", turns-1, errTurn)
		}
		time.Sleep(400 * time.Millisecond)
	}
	if turns < 7 {
		t.Fatalf("only %d turns ran in 3s", turns)
	}
}

// Unset, empty and 0 are off; "abc" and "-5m" are off with a warning. No
// socket is closed after 3 s of silence, longer than any planted default.
func TestResponsesWebsocketIdleCloseOffValues(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		unset   bool
		warning bool
	}{
		{name: "unset", unset: true},
		{name: "empty", value: ""},
		{name: "zero", value: "0"},
		{name: "abc", value: "abc", warning: true},
		{name: "negative", value: "-5m", warning: true},
	}
	previousHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previousHooks) })
	hook := logtest.NewGlobal()

	model, url := startIdleCloseServer(t, 0)
	conns := make([]*websocket.Conn, len(cases))
	for i, tc := range cases {
		hook.Reset()
		setIdleCloseEnv(t, tc.value, tc.unset)
		warned := false
		for _, entry := range hook.AllEntries() {
			if entry.Level == log.WarnLevel && strings.Contains(entry.Message, responsesWebsocketIdleTimeoutEnv) && strings.Contains(entry.Message, "off") {
				warned = true
			}
		}
		if warned != tc.warning {
			t.Fatalf("%s: warning logged = %v, want %v (entries: %v)", tc.name, warned, tc.warning, hook.AllEntries())
		}
		// The socket takes the timeout that is active when it opens.
		conns[i] = dialIdleClose(t, url)
		if errTurn := runIdleCloseTurn(conns[i], model, 1); errTurn != nil {
			t.Fatalf("%s: %v", tc.name, errTurn)
		}
	}
	time.Sleep(3 * time.Second)
	for i, tc := range cases {
		if errTurn := runIdleCloseTurn(conns[i], model, 2); errTurn != nil {
			t.Fatalf("%s: socket did not stay open through 3s of silence: %v", tc.name, errTurn)
		}
	}
}

// A socket that connects and never sends a frame is closed with 1000 "idle
// timeout" after the timeout, and within 2 s of it.
func TestResponsesWebsocketIdleCloseSilentFromConnect(t *testing.T) {
	setIdleCloseEnv(t, "1s", false)
	_, url := startIdleCloseServer(t, 0)
	dialed := time.Now()
	conn := dialIdleClose(t, url)
	closeErr, elapsed := waitIdleClose(t, conn, dialed)
	assertIdleClose(t, closeErr, elapsed, time.Second)
}

// When the timer fires while a client request is already queued, the request
// runs instead of the close: its turn completes on the same socket.
func TestResponsesWebsocketIdleCloseQueuedMessageRunsInstead(t *testing.T) {
	setIdleCloseEnv(t, "1s", false)
	model, url := startIdleCloseServer(t, 0)
	conn := dialIdleClose(t, url)

	// On the first expiry only, the client sends a request and the hook waits
	// until the loop's input queue holds it, so the timer and the message are
	// both ready when the loop decides.
	queuedAtExpiry := make(chan error, 1)
	var fired atomic.Bool
	hook := func(queued func() int) {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		if errWrite := writeIdleCloseTurn(conn, model, 1); errWrite != nil {
			queuedAtExpiry <- errWrite
			return
		}
		deadline := time.Now().Add(5 * time.Second)
		for queued() == 0 {
			if time.Now().After(deadline) {
				queuedAtExpiry <- errors.New("the request never reached the loop's input queue")
				return
			}
			time.Sleep(time.Millisecond)
		}
		queuedAtExpiry <- nil
	}
	responsesWebsocketIdleExpiredHook.Store(&hook)
	t.Cleanup(func() { responsesWebsocketIdleExpiredHook.Store(nil) })

	if errTurn := readIdleCloseTurn(conn, 1); errTurn != nil {
		t.Fatalf("the request queued at expiry did not run: %v", errTurn)
	}
	select {
	case errQueued := <-queuedAtExpiry:
		if errQueued != nil {
			t.Fatal(errQueued)
		}
	default:
		t.Fatal("the turn completed without the timer firing first")
	}
	// The socket is still open: the next close is the idle close after this turn.
	closeErr, elapsed := waitIdleClose(t, conn, time.Now())
	assertIdleClose(t, closeErr, elapsed, time.Second)
}

// With the idle close on, a socket that opens with Codex response steering
// logs one warning per process that duplex sockets are not idle-closed; with
// the idle close off it logs none.
func TestResponsesWebsocketIdleCloseSteeringWarnsOnce(t *testing.T) {
	previousHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previousHooks) })
	logHook := logtest.NewGlobal()
	warnings := func() int {
		n := 0
		for _, entry := range logHook.AllEntries() {
			if entry.Level == log.WarnLevel && strings.Contains(entry.Message, "steering") && strings.Contains(entry.Message, responsesWebsocketIdleTimeoutEnv) {
				n++
			}
		}
		return n
	}
	responsesWebsocketIdleSteeringWarned.Store(false)
	t.Cleanup(func() { responsesWebsocketIdleSteeringWarned.Store(false) })

	cases := []struct {
		name  string
		value string
		want  int
	}{
		{name: "on", value: "1m", want: 1},
		{name: "off", value: "0", want: 0},
	}
	for _, tc := range cases {
		logHook.Reset()
		responsesWebsocketIdleSteeringWarned.Store(false)
		setIdleCloseEnv(t, tc.value, false)
		model, url := startIdleCloseServerWithConfig(t, 0, &sdkconfig.SDKConfig{CodexResponseSteering: true})
		for i := 1; i <= 2; i++ {
			// A completed turn shows the handler is past its setup, warning included.
			if errTurn := runIdleCloseTurn(dialIdleClose(t, url), model, i); errTurn != nil {
				t.Fatalf("%s: socket %d: %v", tc.name, i, errTurn)
			}
		}
		if got := warnings(); got != tc.want {
			t.Fatalf("%s: steering warnings after two sockets = %d, want %d (entries: %v)", tc.name, got, tc.want, logHook.AllEntries())
		}
	}
}
