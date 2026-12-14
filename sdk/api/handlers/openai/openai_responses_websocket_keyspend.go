package openai

// Phi's fork: weekly spend limits on the Responses WebSocket
// (internal/keypolicy/README.md, "Weekly spend limit"). The forwarder calls
// these with one line each; the handler may be nil in tests.

import (
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
)

// keySpendPayloads swaps the account's codex.rate_limits events for the key's.
func (h *OpenAIResponsesAPIHandler) keySpendPayloads(c *gin.Context, payloads [][]byte) [][]byte {
	if h == nil {
		return payloads
	}
	return h.KeySpendWebsocketPayloads(c, payloads)
}

// keySpendError gives an error event the key's headers in place of the account's.
func (h *OpenAIResponsesAPIHandler) keySpendError(c *gin.Context, errMsg *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if h == nil {
		return errMsg
	}
	return h.KeySpendErrorMessage(c, errMsg)
}
