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
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// keySpendCappedKey marks the request's gin context once admission lets one
// of its calls through under a weekly limit. The mark is the request's
// decision for every copy of upstream headers after it (KeySpendUpstreamHeaders,
// the error writers, the WebSocket's events), whatever happens to the key's
// policy meanwhile; on a WebSocket it lasts for the socket.
const keySpendCappedKey = "keyspend.capped"

// admitKeySpend refuses a key at its weekly limit, or calling a model without
// a price, before dispatch. An admitted call of a key with a limit marks the
// request capped and gets the key's limit headers on the response now;
// WriteUpstreamHeaders and the error paths then drop the account's.
func (h *BaseAPIHandler) admitKeySpend(ctx context.Context, entryProtocol string, billingModels []string) *interfaces.ErrorMessage {
	if h == nil || h.KeyPolicy == nil {
		return nil
	}
	apiKey := coreusage.APIKeyFromContext(ctx)
	if refusal := h.KeyPolicy.AdmitSpend(apiKey, entryProtocol, billingModels); refusal != nil {
		return refusal
	}
	if !h.KeyPolicy.HasWeeklyLimit(apiKey) {
		return nil
	}
	ginCtx := ginFrom(ctx)
	if ginCtx == nil {
		return nil
	}
	ginCtx.Set(keySpendCappedKey, true)
	for name, values := range h.KeyPolicy.SpendHeaders(apiKey, entryProtocol) {
		ginCtx.Writer.Header()[name] = values
	}
	return nil
}

func ginFrom(ctx context.Context) *gin.Context {
	if ctx == nil {
		return nil
	}
	ginCtx, _ := ctx.Value("gin").(*gin.Context)
	return ginCtx
}

// keySpendCapped reports whether the request's account limit headers must
// go: admission let one of its calls through under a weekly limit, or the
// key has a limit now (one set while a WebSocket is open).
func (h *BaseAPIHandler) keySpendCapped(c *gin.Context, apiKey string) bool {
	if h == nil || h.KeyPolicy == nil {
		return false
	}
	return (c != nil && c.GetBool(keySpendCappedKey)) || h.KeyPolicy.HasWeeklyLimit(apiKey)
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
	var accounts []*coreauth.Auth
	if h.AuthManager != nil && len(providers) > 0 {
		accounts = h.AuthManager.AccountsForModel(providers, model)
	}
	return h.billingModelsOn(accounts, model)
}

// billingModelsOn is what execution may run for model on the accounts, else
// model, each without its thinking suffix.
func (h *BaseAPIHandler) billingModelsOn(accounts []*coreauth.Auth, model string) []string {
	var out []string
	add := func(name string) {
		if name = withoutThinkingSuffix(name); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, auth := range accounts {
		for _, billed := range h.AuthManager.BillingModels(auth, model) {
			add(billed)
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
	return withImageToolModel(h.keySpendBillingModels(ctx, providers, model), slices.Contains(providers, "codex"), rawJSON)
}

func withImageToolModel(models []string, codex bool, rawJSON []byte) []string {
	if len(models) == 0 || !codex || !hasImageGenerationTool(rawJSON) {
		return models
	}
	if image := keyspend.CodexImageToolModel(rawJSON); image != "" && !slices.Contains(models, image) {
		models = append(models, image)
	}
	return models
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
// upstream's headers of a capped request (keySpendCapped), on every entry
// protocol: the key's own headers, which admission wrote, are its only
// limits. Other headers pass. The execution paths call it on the headers they
// return, and the error writers on msg.Addon.
func (h *BaseAPIHandler) KeySpendUpstreamHeaders(ctx context.Context, src http.Header) http.Header {
	if len(src) == 0 || ctx == nil || !h.keySpendCapped(ginFrom(ctx), coreusage.APIKeyFromContext(ctx)) {
		return src
	}
	return withoutLimitFamilies(src)
}

// KeySpendErrorAddon is KeySpendUpstreamHeaders for an error writer's msg.Addon.
func (h *BaseAPIHandler) KeySpendErrorAddon(c *gin.Context, addon http.Header) http.Header {
	if len(addon) == 0 || c == nil || c.Request == nil || !h.keySpendCapped(c, coreusage.APIKeyFromContext(c.Request.Context())) {
		return addon
	}
	return withoutLimitFamilies(addon)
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
// execution path, as a duplex follow-up does, against the key's weekly limit,
// so a limit set while the socket is open applies to its next turn. It prices
// what the socket's bound execution runs, whatever model the turn names: the
// routed model of target on the bound account authID, as admission prices a
// native call to them (on every account of target's providers while no
// account is bound yet). It returns the refusal to send instead of the turn.
func (h *BaseAPIHandler) AdmitKeySpendTurn(ctx context.Context, target ExecutionPoolTarget, authID string, rawJSON []byte) *interfaces.ErrorMessage {
	if h == nil || h.KeyPolicy == nil {
		return nil
	}
	apiKey := coreusage.APIKeyFromContext(ctx)
	var models []string
	if h.KeyPolicy.HasWeeklyLimit(apiKey) {
		providers := target.Providers
		var accounts []*coreauth.Auth
		if h.AuthManager != nil {
			if auth, ok := h.AuthManager.GetByID(authID); ok && auth != nil {
				accounts, providers = []*coreauth.Auth{auth}, []string{auth.Provider}
			} else if len(providers) > 0 {
				accounts = h.AuthManager.AccountsForModel(providers, target.Model)
			}
		}
		models = withImageToolModel(h.billingModelsOn(accounts, target.Model), slices.Contains(providers, "codex"), rawJSON)
	}
	return h.KeyPolicy.AdmitSpend(apiKey, "openai-response", models)
}

// KeySpendWebsocketPayloads drops the account's codex.rate_limits events and
// error-event limit headers on a capped Responses WebSocket
// (keySpendCapped), and gives the client the key's codex.rate_limits event
// before each response.created and the key's headers on error events, while
// the key still has a limit to report.
func (h *BaseAPIHandler) KeySpendWebsocketPayloads(c *gin.Context, payloads [][]byte) [][]byte {
	if c == nil || c.Request == nil {
		return payloads
	}
	apiKey := coreusage.APIKeyFromContext(c.Request.Context())
	if !h.keySpendCapped(c, apiKey) {
		return payloads
	}
	standings := h.KeyPolicy.SpendStandings(apiKey)
	out := make([][]byte, 0, len(payloads)+1)
	for _, payload := range payloads {
		switch ojson.GetBytesNoCopy(payload, "type").String() {
		case "codex.rate_limits":
			continue
		case "response.created":
			if len(standings) > 0 {
				out = append(out, keyspend.CodexRateLimitsEvent(standings))
			}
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

// KeySpendErrorMessage gives a Responses WebSocket error event of a capped
// socket (keySpendCapped) the key's Codex headers in place of the account's.
func (h *BaseAPIHandler) KeySpendErrorMessage(c *gin.Context, errMsg *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if c == nil || c.Request == nil || errMsg == nil {
		return errMsg
	}
	apiKey := coreusage.APIKeyFromContext(c.Request.Context())
	if !h.keySpendCapped(c, apiKey) {
		return errMsg
	}
	headers := h.KeyPolicy.SpendHeaders(apiKey, "openai-response")
	addon := withoutLimitFamilies(errMsg.Addon)
	for name, values := range headers {
		addon[name] = values
	}
	out := *errMsg
	out.Addon = addon
	return &out
}
