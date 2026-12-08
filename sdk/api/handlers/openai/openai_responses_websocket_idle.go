package openai

// Phi's fork: close idle Responses WebSockets.
//
// Codex keeps one socket per session open and never closes it while idle, so
// idle sockets pile up at the reverse proxy in front of CPA and use up its
// per-IP connection slots. With CPA_RESPONSES_WS_IDLE_TIMEOUT set, the socket's
// turn loop closes it with code 1000 once it has waited that long for the next
// client message. Turns run inline in that loop, so the timer never fires
// during a turn. Codex opens a new socket before its next request.

import (
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	log "github.com/sirupsen/logrus"
)

const (
	responsesWebsocketIdleTimeoutEnv  = "CPA_RESPONSES_WS_IDLE_TIMEOUT"
	responsesWebsocketIdleCloseReason = "idle timeout"
)

// responsesWebsocketIdleTimeout is the active idle timeout; 0 is off. It is
// read from the environment once at startup and applies to sockets opened later.
var responsesWebsocketIdleTimeout atomic.Int64

func init() {
	loadResponsesWebsocketIdleTimeout()
}

// loadResponsesWebsocketIdleTimeout reads CPA_RESPONSES_WS_IDLE_TIMEOUT, a Go
// duration such as 10m, logs the active value when the variable is set, and
// stores it. Unset, empty and 0 mean off; an invalid or negative value logs a
// warning and means off.
func loadResponsesWebsocketIdleTimeout() {
	raw, _ := os.LookupEnv(responsesWebsocketIdleTimeoutEnv)
	raw = strings.TrimSpace(raw)
	var timeout time.Duration
	if raw != "" {
		parsed, errParse := time.ParseDuration(raw)
		switch {
		case errParse != nil || parsed < 0:
			log.Warnf("responses websocket: %s=%q is not a non-negative duration such as 10m; idle close is off", responsesWebsocketIdleTimeoutEnv, raw)
		case parsed == 0:
			log.Infof("responses websocket: idle close is off (%s=%s)", responsesWebsocketIdleTimeoutEnv, raw)
		default:
			timeout = parsed
			log.Infof("responses websocket: idle close after %s without a turn or client message (%s)", timeout, responsesWebsocketIdleTimeoutEnv)
		}
	}
	responsesWebsocketIdleTimeout.Store(int64(timeout))
}

// responsesWebsocketIdleTimer belongs to one socket's turn loop.
type responsesWebsocketIdleTimer struct {
	timeout time.Duration
	timer   *time.Timer
	since   time.Time
}

// newResponsesWebsocketIdleTimer takes the active timeout; with 0 it never fires.
func newResponsesWebsocketIdleTimer() *responsesWebsocketIdleTimer {
	return &responsesWebsocketIdleTimer{timeout: time.Duration(responsesWebsocketIdleTimeout.Load())}
}

// restart starts counting again; the loop calls it each time it begins to
// wait for a client message, that is after every client message and turn.
func (t *responsesWebsocketIdleTimer) restart() {
	if t.timeout <= 0 {
		return
	}
	t.since = time.Now()
	if t.timer == nil {
		t.timer = time.NewTimer(t.timeout)
		return
	}
	t.timer.Reset(t.timeout)
}

// expired fires once the loop has waited the timeout; nil (never) when off.
func (t *responsesWebsocketIdleTimer) expired() <-chan time.Time {
	if t.timer == nil {
		return nil
	}
	return t.timer.C
}

func (t *responsesWebsocketIdleTimer) stop() {
	if t.timer != nil {
		t.timer.Stop()
	}
}

// close sends close code 1000 with reason "idle timeout" and closes the socket.
// The caller then returns from the loop, whose cleanup closes the upstream session.
func (t *responsesWebsocketIdleTimer) close(writer *responsesWebsocketWriter, sessionID, clientAddress string) {
	idle := time.Since(t.since).Round(time.Millisecond)
	// sent is false when the close frame was not written: the write failed, a
	// Ping held the writer, or another path was already closing the socket.
	sent, errClose := writer.closeWithCloseFrame(websocket.CloseNormalClosure, responsesWebsocketIdleCloseReason)
	if !sent {
		log.Warnf("responses websocket: idle close sent no close frame id=%s remote=%s idle=%s error=%v", sessionID, clientAddress, idle, errClose)
		return
	}
	log.Infof("responses websocket: idle close id=%s remote=%s idle=%s", sessionID, clientAddress, idle)
}
