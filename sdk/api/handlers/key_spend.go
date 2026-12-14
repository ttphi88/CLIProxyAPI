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
// priced by: every model execution may run on each account that serves the
// routed model (the whole pool of a pooled alias; an exact suffixed alias
// resolves as execution resolves it), else the routed model, each without its
// thinking suffix. Plugin and Home paths pass no providers and bill their
// model. It returns nil for a key without a weekly limit, which needs no
// check. Token counts use it alone: they run no image tool.
func (h *BaseAPIHandler) keySpendBillingModels(ctx context.Context, providers []string, model string) []string {
	if h == nil || h.KeyPolicy == nil || !h.KeyPolicy.HasWeeklyLimit(coreusage.APIKeyFromContext(ctx)) {
		return nil
	}
	var out []string
	add := func(name string) {
		if name = withoutThinkingSuffix(name); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	if h.AuthManager != nil && len(providers) > 0 {
		for _, auth := range h.AuthManager.AccountsForModel(providers, model) {
			for _, billed := range h.AuthManager.BillingModels(auth, model) {
				add(billed)
			}
		}
	}
	if len(out) == 0 {
		add(model)
	}
	return out
}

// keySpendCallModels adds, to the billing models of a call routed to Codex
// whose request carries an image_generation tool, the model that tool bills.
// A tool the executor adds on its own is charged at the book's highest rates
// when its model has no price.
func (h *BaseAPIHandler) keySpendCallModels(ctx context.Context, providers []string, model string, rawJSON []byte) []string {
	out := h.keySpendBillingModels(ctx, providers, model)
	if len(out) == 0 || !slices.Contains(providers, "codex") || !hasImageGenerationTool(rawJSON) {
		return out
	}
	if image := keyspend.CodexImageToolModel(rawJSON); image != "" && !slices.Contains(out, image) {
		out = append(out, image)
	}
	return out
}

func hasImageGenerationTool(body []byte) bool {
	tools := ojson.GetBytesNoCopy(body, "tools")
	if !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		if tool.Get("type").String() == "image_generation" {
			return true
		}
	}
	return false
}

func withoutThinkingSuffix(model string) string {
	name := strings.TrimSpace(model)
	if parsed := thinking.ParseSuffix(name); parsed.ModelName != "" {
		name = strings.TrimSpace(parsed.ModelName)
	}
	return name
}

// KeySpendUpstreamHeaders drops every account limit header family from the
// upstream's headers when the calling key has a weekly limit, on every entry
// protocol: the key's own headers, which admission wrote, are its only
// limits. Other headers pass. The execution paths call it on the headers they
// return, and the error writers on msg.Addon.
func (h *BaseAPIHandler) KeySpendUpstreamHeaders(ctx context.Context, src http.Header) http.Header {
	if len(src) == 0 || h == nil || h.KeyPolicy == nil || ctx == nil || !h.KeyPolicy.HasWeeklyLimit(coreusage.APIKeyFromContext(ctx)) {
		return src
	}
	return withoutLimitFamilies(src)
}

// KeySpendErrorAddon is KeySpendUpstreamHeaders for an error writer's msg.Addon.
func (h *BaseAPIHandler) KeySpendErrorAddon(c *gin.Context, addon http.Header) http.Header {
	if c == nil || c.Request == nil {
		return addon
	}
	return h.KeySpendUpstreamHeaders(c.Request.Context(), addon)
}

func withoutLimitFamilies(src http.Header) http.Header {
	out := make(http.Header, len(src))
	for name, values := range src {
		if keyspend.HeaderFamily(name) == keyspend.FamilyNone {
			out[name] = values
		}
	}
	return out
}

// AdmitKeySpendTurn checks a Responses WebSocket turn that skips the
// execution path, as a duplex follow-up does, against the key's weekly limit
// with the turn's model, so a limit set while the socket is open applies to
// its next turn. It returns the refusal to send instead of the turn.
func (h *BaseAPIHandler) AdmitKeySpendTurn(ctx context.Context, model string, rawJSON []byte) *interfaces.ErrorMessage {
	if h == nil || h.KeyPolicy == nil {
		return nil
	}
	if turnModel := strings.TrimSpace(ojson.GetBytesNoCopy(rawJSON, "model").String()); turnModel != "" {
		model = turnModel
	}
	providers := RegisteredModelProviders(model, withoutThinkingSuffix(model))
	return h.KeyPolicy.AdmitSpend(coreusage.APIKeyFromContext(ctx), "openai-response", h.keySpendCallModels(ctx, providers, model, rawJSON))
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
		case "error", "response.failed":
			payload = withKeyLimitHeaders(payload, keyspend.Headers(keyspend.ClientCodex, standings))
		}
		out = append(out, payload)
	}
	return out
}

// withKeyLimitHeaders rewrites a forwarded error event's headers object: the
// account's limit headers go, other headers stay and the key's are added.
func withKeyLimitHeaders(payload []byte, key http.Header) []byte {
	headers := ojson.GetBytesNoCopy(payload, "headers")
	if !headers.IsObject() {
		return payload
	}
	doc := ojson.NewDoc([]byte(`{}`))
	headers.ForEach(func(name, value ojson.Result) bool {
		if keyspend.HeaderFamily(name.String()) == keyspend.FamilyNone {
			_ = doc.SetRawBytes(escapeJSONPath(name.String()), []byte(value.Raw))
		}
		return true
	})
	for name, values := range key {
		if len(values) > 0 && name != "Content-Type" {
			_ = doc.Set(escapeJSONPath(name), values[0])
		}
	}
	out := ojson.NewDoc(payload)
	if err := out.SetRawBytes("headers", doc.Bytes()); err != nil {
		return payload
	}
	return out.Bytes()
}

// escapeJSONPath makes a header name one path element.
func escapeJSONPath(name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(name, `\`, `\\`), ".", `\.`)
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
	addon := withoutLimitFamilies(errMsg.Addon)
	for name, values := range headers {
		addon[name] = values
	}
	out := *errMsg
	out.Addon = addon
	return &out
}
