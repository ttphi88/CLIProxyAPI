package handlers

// Phi's fork: weekly spend admission after routing, before provider dispatch,
// and the key's limit headers in place of the account's
// (internal/keypolicy/README.md, "Weekly spend limit"). The upstream files
// call these with one line each.

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// admitKeySpend refuses a key at its weekly limit, or calling a model without
// a price, before dispatch. An admitted key with a limit gets its limit
// headers on the response now; WriteUpstreamHeaders and the error paths then
// drop the account's.
func (h *BaseAPIHandler) admitKeySpend(ctx context.Context, entryProtocol string, billingModels []string) *interfaces.ErrorMessage {
	if h == nil || h.KeyPolicy == nil {
		return nil
	}
	apiKey := coreusage.APIKeyFromContext(ctx)
	if refusal := h.KeyPolicy.AdmitSpend(apiKey, entryProtocol, billingModels); refusal != nil {
		return refusal
	}
	if headers := h.KeyPolicy.SpendHeaders(apiKey, entryProtocol); headers != nil {
		if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil {
			for name, values := range headers {
				ginCtx.Writer.Header()[name] = values
			}
		}
	}
	return nil
}

// keySpendBillingModels names the models the call's usage records will be
// priced by: each account's execution model for the routed model (an alias
// resolves to its upstream name), else the routed model, without a thinking
// suffix; on Codex also the image tool's model, which the executor may add.
// Plugin and Home paths pass no providers and bill their model. It returns
// nil for a key without a weekly limit, which needs no check.
func (h *BaseAPIHandler) keySpendBillingModels(ctx context.Context, providers []string, model string, rawJSON []byte) []string {
	if h == nil || h.KeyPolicy == nil || !h.KeyPolicy.HasWeeklyLimit(coreusage.APIKeyFromContext(ctx)) {
		return nil
	}
	base := withoutThinkingSuffix(model)
	var out []string
	if h.AuthManager != nil && len(providers) > 0 {
		for _, auth := range h.AuthManager.AccountsForModel(providers, base) {
			if resolved := withoutThinkingSuffix(h.AuthManager.ResolveExecutionModel(auth, base)); resolved != "" && !slices.Contains(out, resolved) {
				out = append(out, resolved)
			}
		}
	}
	if len(out) == 0 {
		out = append(out, base)
	}
	if slices.Contains(providers, "codex") {
		if image := keyspend.CodexImageToolModel(rawJSON); image != "" && !slices.Contains(out, image) {
			out = append(out, image)
		}
	}
	return out
}

func withoutThinkingSuffix(model string) string {
	name := strings.TrimSpace(model)
	if parsed := thinking.ParseSuffix(name); parsed.ModelName != "" {
		name = strings.TrimSpace(parsed.ModelName)
	}
	return name
}

// WithoutAccountLimitHeaders drops the account's limit headers from src when
// dst already carries a limit header, which only admitKeySpend sets before
// the upstream's headers are copied: the key's values win. The success copy
// (WriteUpstreamHeaders) and the error writers call it.
func WithoutAccountLimitHeaders(dst, src http.Header) http.Header {
	if len(src) == 0 || !hasLimitHeader(dst) {
		return src
	}
	out := make(http.Header, len(src))
	for name, values := range src {
		if keyspend.HeaderFamily(name) == keyspend.FamilyNone {
			out[name] = values
		}
	}
	return out
}

func hasLimitHeader(h http.Header) bool {
	for name := range h {
		if keyspend.HeaderFamily(name) != keyspend.FamilyNone {
			return true
		}
	}
	return false
}

// KeySpendWebsocketPayloads gives a Responses WebSocket client of a key with
// a weekly limit the key's codex.rate_limits event before each
// response.created and drops the account's.
func (h *BaseAPIHandler) KeySpendWebsocketPayloads(c *gin.Context, payloads [][]byte) [][]byte {
	if h == nil || h.KeyPolicy == nil || c == nil || c.Request == nil {
		return payloads
	}
	standings := h.KeyPolicy.SpendStandings(coreusage.APIKeyFromContext(c.Request.Context()))
	if len(standings) == 0 {
		return payloads
	}
	out := make([][]byte, 0, len(payloads)+1)
	for _, payload := range payloads {
		switch ojson.GetBytesNoCopy(payload, "type").String() {
		case "codex.rate_limits":
			continue
		case "response.created":
			out = append(out, keyspend.CodexRateLimitsEvent(standings))
		}
		out = append(out, payload)
	}
	return out
}

// KeySpendErrorMessage gives a Responses WebSocket error event of a key with a
// weekly limit the key's Codex headers in place of the account's.
func (h *BaseAPIHandler) KeySpendErrorMessage(c *gin.Context, errMsg *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if h == nil || h.KeyPolicy == nil || c == nil || c.Request == nil || errMsg == nil {
		return errMsg
	}
	headers := h.KeyPolicy.SpendHeaders(coreusage.APIKeyFromContext(c.Request.Context()), "openai-response")
	if headers == nil {
		return errMsg
	}
	addon := http.Header{}
	for name, values := range WithoutAccountLimitHeaders(headers, errMsg.Addon) {
		addon[name] = values
	}
	for name, values := range headers {
		addon[name] = values
	}
	out := *errMsg
	out.Addon = addon
	return &out
}
