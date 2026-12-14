package openai

// Phi's fork: weekly spend limits on the Responses WebSocket
// (internal/keypolicy/README.md, "Weekly spend limit"). The forwarder calls
// these with one line each; the handler may be nil in tests.

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// keySpendPayloads swaps the account's codex.rate_limits events for the key's.
func (h *OpenAIResponsesAPIHandler) keySpendPayloads(c *gin.Context, payloads [][]byte) [][]byte {
	if h == nil {
		return payloads
	}
	return h.KeySpendWebsocketPayloads(c, payloads)
}

// trackWebsocketSession registers the socket for a graceful stop's drain.
func (h *OpenAIResponsesAPIHandler) trackWebsocketSession(cancel context.CancelCauseFunc) (<-chan struct{}, func()) {
	if h == nil || h.BaseAPIHandler == nil {
		return nil, func() {}
	}
	return h.Websockets.Track(cancel)
}

// keySpendTurn admits a duplex follow-up turn, which never reaches the
// execution path's admission, against the socket key's weekly limit. Its
// refusal goes to the client as the turn's error event, before dispatch.
func (h *OpenAIResponsesAPIHandler) keySpendTurn(apiKey, model string, payload []byte) *interfaces.ErrorMessage {
	if h == nil || h.BaseAPIHandler == nil {
		return nil
	}
	return h.AdmitKeySpendTurn(coreusage.WithAPIKey(context.Background(), apiKey), model, payload)
}

// keySpendError gives an error event the key's headers in place of the account's.
func (h *OpenAIResponsesAPIHandler) keySpendError(c *gin.Context, errMsg *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if h == nil {
		return errMsg
	}
	return h.KeySpendErrorMessage(c, errMsg)
}
