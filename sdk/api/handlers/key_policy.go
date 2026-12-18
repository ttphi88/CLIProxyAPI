package handlers

// Phi's fork: client-key policy hooks for the execution handlers
// (internal/keypolicy). The upstream files call these with one line each.

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// admitKeyPolicy checks the model the client sent, and that the body names
// it once, against the key's policy, before the model router, plugin
// executors and Home grants. For a key with a reserve it attaches the account
// gate every pick path consults.
func (h *BaseAPIHandler) admitKeyPolicy(ctx context.Context, requestedModel string, rawJSON []byte) (context.Context, *keypolicy.Gate, *interfaces.ErrorMessage) {
	if h == nil || h.KeyPolicy == nil {
		return ctx, nil, nil
	}
	var accounts keypolicy.AccountLister
	if h.AuthManager != nil {
		accounts = h.AuthManager.AccountsForModel
	}
	gate, refusal := h.KeyPolicy.Admit(coreusage.APIKeyFromContext(ctx), requestedModel, rawJSON, accounts)
	if refusal != nil {
		return ctx, nil, refusal
	}
	if gate != nil {
		ctx = coreauth.WithAccountGate(ctx, gate)
	}
	return ctx, gate, nil
}

// refusedStream returns a closed error channel carrying the refusal.
func refusedStream(msg *interfaces.ErrorMessage) (<-chan []byte, <-chan *interfaces.ErrorMessage) {
	errChan := make(chan *interfaces.ErrorMessage, 1)
	errChan <- msg
	close(errChan)
	return nil, errChan
}

// keyPolicyRefusal replaces CPA's "no account" error with a 429 when the
// key's reserve blocked the accounts that could serve the request. format is
// the SourceFormat of the options the selection ran with. The refusal drops
// the key's limit headers that spend admission wrote: they would show the
// key's weekly spend as the reason, and Claude Code would hide the message.
func keyPolicyRefusal(ctx context.Context, gate *keypolicy.Gate, errMsg *interfaces.ErrorMessage, err error, format sdktranslator.Format, providers []string, model string) *interfaces.ErrorMessage {
	refusal := gate.Refusal(err, format, providers, model)
	if refusal == nil {
		return errMsg
	}
	if ginCtx := ginFrom(ctx); ginCtx != nil {
		header := ginCtx.Writer.Header()
		for name := range header {
			if keyspend.HeaderFamily(name) != keyspend.FamilyNone {
				header.Del(name)
			}
		}
	}
	return refusal
}

// filterModelListForKey hides the models the client key may not call.
func (h *BaseAPIHandler) filterModelListForKey(c *gin.Context, body []byte) []byte {
	if h == nil || h.KeyPolicy == nil || c == nil || c.Request == nil {
		return body
	}
	return h.KeyPolicy.FilterModelList(coreusage.APIKeyFromContext(c.Request.Context()), body)
}

// KeyPolicyAllowsModel reports whether the request's client key may call the
// model; used to hide a disallowed model's details.
func (h *BaseAPIHandler) KeyPolicyAllowsModel(c *gin.Context, model string) bool {
	if h == nil || h.KeyPolicy == nil || c == nil || c.Request == nil {
		return true
	}
	return h.KeyPolicy.AllowsModel(coreusage.APIKeyFromContext(c.Request.Context()), model)
}

// KeyPolicyRefusesDuplex reports whether the client key has a policy, so a
// Responses WebSocket must not use the Codex duplex path: its follow-up
// response.create frames start new responses on the bound account without a
// new account pick, which would skip the reserve gate.
func (h *BaseAPIHandler) KeyPolicyRefusesDuplex(c *gin.Context) bool {
	if h == nil || h.KeyPolicy == nil || c == nil || c.Request == nil {
		return false
	}
	return h.KeyPolicy.HasPolicy(coreusage.APIKeyFromContext(c.Request.Context()))
}
