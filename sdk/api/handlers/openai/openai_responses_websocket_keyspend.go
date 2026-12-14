package openai

// Phi's fork: weekly spend limits on the Responses WebSocket
// (internal/keypolicy/README.md, "Weekly spend limit"). The forwarder calls
// these with one line each; the handler may be nil in tests.

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// keySpendPayloads swaps the account's codex.rate_limits events for the key's.
func (h *OpenAIResponsesAPIHandler) keySpendPayloads(c *gin.Context, payloads [][]byte) [][]byte {
	if h == nil {
		return payloads
	}
	return h.KeySpendWebsocketPayloads(c, payloads)
}

// websocketStopKey holds the socket's *websocketStop on its gin context.
const websocketStopKey = "keyspend.websocket-stop"

// websocketStop is what the code that starts a turn on the socket needs of a
// graceful stop: whether the server is draining, and how to close the socket
// with 1001. The handler loop, the forwarder (for duplex turns) and the
// duplex turn gate read it; WebsocketSessions owns the state.
type websocketStop struct {
	draining <-chan struct{}
	goAway   func()
}

// trackWebsocketSession registers the socket for a graceful stop's drain. At
// the drain's deadline the socket's context ends and its connection closes,
// which also releases a write blocked on a client that doesn't read.
func (h *OpenAIResponsesAPIHandler) trackWebsocketSession(c *gin.Context, writer *responsesWebsocketWriter, cancel context.CancelCauseFunc) (<-chan struct{}, func()) {
	if h == nil || h.BaseAPIHandler == nil {
		return nil, func() {}
	}
	draining, leave := h.Websockets.Track(func(cause error) {
		cancel(cause)
		_ = writer.conn.Close()
	})
	c.Set(websocketStopKey, &websocketStop{draining: draining, goAway: func() {
		_, _ = writer.closeWithCloseFrame(websocket.CloseGoingAway, "server stopping")
	}})
	return draining, leave
}

func websocketStopFrom(c *gin.Context) *websocketStop {
	if c == nil {
		return nil
	}
	value, _ := c.Get(websocketStopKey)
	stop, _ := value.(*websocketStop)
	return stop
}

// drainingChan is closed when the server starts draining; nil (never ready)
// for an untracked socket.
func (s *websocketStop) drainingChan() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.draining
}

func (s *websocketStop) isDraining() bool {
	select {
	case <-s.drainingChan():
		return s != nil
	default:
		return false
	}
}

// refusesTurn reports whether a new turn must not start because the server
// is draining; it then closes the socket with 1001 first.
func (s *websocketStop) refusesTurn() bool {
	if !s.isDraining() {
		return false
	}
	s.goAway()
	return true
}

// keySpendTurn admits a duplex follow-up turn, which never reaches the
// execution path's admission. During a graceful stop it starts no turn: it
// closes the socket with 1001. Otherwise it checks the socket key's weekly
// limit, priced by the route and account the turn's execution is bound to.
// Its refusal goes to the client as the turn's error event, before dispatch.
func (h *OpenAIResponsesAPIHandler) keySpendTurn(c *gin.Context, apiKey string, turn *responsesWebsocketActiveTurnDisconnectState, payload []byte) *interfaces.ErrorMessage {
	if websocketStopFrom(c).refusesTurn() {
		return &interfaces.ErrorMessage{StatusCode: http.StatusServiceUnavailable, Error: handlers.ErrServerStopping}
	}
	if h == nil || h.BaseAPIHandler == nil {
		return nil
	}
	var target handlers.ExecutionPoolTarget
	authID := ""
	if turn != nil {
		if bound := turn.poolTarget.Load(); bound != nil {
			target = *bound
		}
		if id := turn.lastAttemptedAuthID.Load(); id != nil {
			authID = *id
		}
	}
	return h.AdmitKeySpendTurn(coreusage.WithAPIKey(context.Background(), apiKey), target, authID, payload)
}

// keySpendError gives an error event the key's headers in place of the account's.
func (h *OpenAIResponsesAPIHandler) keySpendError(c *gin.Context, errMsg *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if h == nil {
		return errMsg
	}
	return h.KeySpendErrorMessage(c, errMsg)
}
