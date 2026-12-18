package keypolicy

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	claudemodels "github.com/router-for-me/CLIProxyAPI/v8/internal/client/claude/models"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// modelRoutes are the routes a key with a policy may use. Each reaches an
// upstream account only through the execution handlers, which check the model
// and attach the account gate. Every other authenticated route refuses such a
// key, so a route added upstream can't bypass the policy.
var modelRoutes = map[string]bool{
	"/v1/models":                           true,
	"/v1/models/*model":                    true,
	"/v1/chat/completions":                 true,
	"/v1/completions":                      true,
	"/v1/messages":                         true,
	"/v1/messages/count_tokens":            true,
	"/v1/responses":                        true,
	"/v1/responses/compact":                true,
	"/v1/decisions":                        true,
	"/backend-api/codex/responses":         true,
	"/backend-api/codex/responses/compact": true,
	"/v1beta/models":                       true,
	"/v1beta/models/*action":               true,
	"/api/oauth/usage":                     true, // the key's own weekly usage
	"/backend-api/wham/usage":              true,
}

// AccountLister returns the enabled accounts of the providers that serve model.
type AccountLister func(providers []string, model string) []*coreauth.Auth

// Enforcer applies the stored policies to requests. A nil Enforcer enforces nothing.
type Enforcer struct {
	store    *Store
	readings *Readings
	meter    *keyspend.Meter // weekly spend; set by WithMeter
	now      func() time.Time
}

// NewEnforcer returns nil for a nil store, which turns enforcement off.
// readings may be nil; the reserve rule then sees only live snapshots.
func NewEnforcer(store *Store, readings *Readings) *Enforcer {
	if store == nil {
		return nil
	}
	return &Enforcer{store: store, readings: readings, now: time.Now}
}

// policyFor returns the policy for a client key. A request without a key (no
// access providers configured) has no policy.
func (e *Enforcer) policyFor(apiKey string) (Policy, bool, *interfaces.ErrorMessage) {
	if e == nil || apiKey == "" {
		return Policy{}, false, nil
	}
	policy, ok, err := e.store.Lookup(HashKey(apiKey))
	if err != nil {
		return Policy{}, false, unavailable()
	}
	return policy, ok, nil
}

// Admit checks the model the client sent. For a policy with reserves it
// returns the gate that keeps the request off accounts at or below them. body
// is the request body as the client sent it; one that names "model" twice is
// refused, because the check reads the first while an upstream parser may
// read the last.
func (e *Enforcer) Admit(apiKey, requestedModel string, body []byte, accounts AccountLister) (*Gate, *interfaces.ErrorMessage) {
	policy, ok, refusal := e.policyFor(apiKey)
	if refusal != nil || !ok {
		return nil, refusal
	}
	if repeatsModelField(body) {
		return nil, newRefusal(http.StatusBadRequest, "invalid_request_error", "duplicate_model_field",
			`the request body names "model" more than once`, 0)
	}
	if !policy.AllowsModel(requestedModel) {
		// The code is model_not_found because Codex retries a 403 with any
		// other code five times, and then five more after it falls back from
		// WebSocket to HTTPS; it never retries model_not_found.
		return nil, newRefusal(http.StatusForbidden, "permission_error", "model_not_found",
			fmt.Sprintf("model %q is not allowed for this API key", requestedModel), 0)
	}
	if len(policy.Reserves) == 0 {
		return nil, nil
	}
	return &Gate{policy: policy, readings: e.readings, now: e.now, accounts: accounts}, nil
}

// repeatsModelField reports whether a JSON object body has more than one
// top-level "model" key, comparing names after decoding escapes.
func repeatsModelField(body []byte) bool {
	root := ojson.ParseBytes(body)
	if !root.IsObject() {
		return false
	}
	seen, repeated := false, false
	root.ForEach(func(key, _ ojson.Result) bool {
		if key.String() == "model" {
			repeated = seen
			seen = true
		}
		return !repeated
	})
	return repeated
}

// AdmitAnonymous refuses a request that authenticated to no client key, which
// happens when the key list is empty: upstream then lets every request
// through, while a proxy with key policies must fail closed.
func (e *Enforcer) AdmitAnonymous() *interfaces.ErrorMessage {
	if e == nil {
		return nil
	}
	return newRefusal(http.StatusUnauthorized, "authentication_error", "no_client_keys",
		"no client API key is configured; with API key policies on, requests need a client key", 0)
}

// AdmitRoute refuses every route outside modelRoutes for a key with a policy,
// and every authenticated route while the store is broken.
func (e *Enforcer) AdmitRoute(apiKey, route string) *interfaces.ErrorMessage {
	_, ok, refusal := e.policyFor(apiKey)
	if refusal != nil || !ok || modelRoutes[route] {
		return refusal
	}
	return newRefusal(http.StatusForbidden, "permission_error", "route_not_allowed",
		"this API key may use only the model routes", 0)
}

// HasPolicy reports whether a policy applies to the key. A broken store
// counts as a policy, so callers fail closed.
func (e *Enforcer) HasPolicy(apiKey string) bool {
	_, ok, refusal := e.policyFor(apiKey)
	return ok || refusal != nil
}

// AllowsModel reports whether the key may see and call the model. Keys
// without a policy may call every model.
func (e *Enforcer) AllowsModel(apiKey, model string) bool {
	policy, ok, refusal := e.policyFor(apiKey)
	if refusal != nil {
		return false
	}
	return !ok || policy.AllowsModel(model)
}

var unknownListShape sync.Once

// FilterModelList hides the models the key may not call. It keeps every other
// field, filters data[].id (OpenAI, Claude) and models[].name without
// "models/" (Gemini) or models[].slug (Codex client format), and recomputes
// Claude's first_id and last_id. A Codex entry the key may not call stays in
// the list with "visibility":"hide": Codex merges this list by slug into the
// models it ships with, so a dropped entry would still show from its own copy.
// An unknown shape passes through: the request check, not the list, is the
// security boundary.
func (e *Enforcer) FilterModelList(apiKey string, body []byte) []byte {
	policy, ok, refusal := e.policyFor(apiKey)
	if refusal == nil && (!ok || policy.Models.Mode == ModelsAll) {
		return body
	}
	allows := func(id string) bool { return refusal == nil && policy.AllowsModel(id) }
	root := ojson.ParseBytes(body)
	doc := ojson.NewDoc(body)
	filtered := false
	for _, field := range []string{"data", "models"} {
		list := root.Get(field)
		if !list.IsArray() {
			continue
		}
		filtered = true
		// Anthropic-format lists (with first_id) carry non-Claude models as
		// claude-fable-5-dd-<reversed id>, which /v1/messages decodes before
		// the model check; the list is checked the same way.
		claudeList := field == "data" && root.Get("first_id").Exists()
		kept := make([]string, 0, len(list.Array()))
		var ids []string
		for _, item := range list.Array() {
			id := modelListID(field, item)
			checked := id
			if claudeList {
				checked = claudemodels.ResolveClaudeModelIDPrefix(id)
			}
			if id == "" || !allows(checked) {
				if hidden, ok := hiddenCodexEntry(field, item); ok {
					kept = append(kept, hidden)
				}
				continue
			}
			kept = append(kept, item.Raw)
			ids = append(ids, id)
		}
		if err := doc.SetRaw(field, "["+strings.Join(kept, ",")+"]"); err != nil {
			log.WithError(err).Warn("key policy: could not filter the model list")
			return []byte(`{"object":"list","data":[]}`)
		}
		if claudeList {
			setOrNull(doc, "first_id", ids, 0)
			setOrNull(doc, "last_id", ids, len(ids)-1)
		}
	}
	if !filtered {
		unknownListShape.Do(func() {
			log.Warn("key policy: model list has an unknown shape; passing it through unfiltered")
		})
		return body
	}
	return doc.Bytes()
}

// hiddenCodexEntry returns a Codex client-format entry (models[] with a slug)
// with its visibility set to "hide", which keeps it out of Codex's model picker.
func hiddenCodexEntry(field string, item ojson.Result) (string, bool) {
	if field != "models" || item.Get("slug").String() == "" {
		return "", false
	}
	entry := ojson.NewDocString(item.Raw)
	if err := entry.Set("visibility", "hide"); err != nil {
		return "", false
	}
	return string(entry.Bytes()), true
}

func modelListID(field string, item ojson.Result) string {
	if field == "data" {
		return item.Get("id").String()
	}
	if name := item.Get("name").String(); name != "" {
		return strings.TrimPrefix(name, "models/")
	}
	if slug := item.Get("slug").String(); slug != "" {
		return slug
	}
	return item.Get("id").String()
}

func setOrNull(doc *ojson.Doc, field string, ids []string, index int) {
	if index < 0 || index >= len(ids) {
		_ = doc.SetRaw(field, "null")
		return
	}
	_ = doc.Set(field, ids[index])
}

// Gate is the per-request account filter for a key with reserves. It is
// immutable after Admit.
type Gate struct {
	policy   Policy
	readings *Readings
	now      func() time.Time
	accounts AccountLister
}

// AllowAccount allows an account only when every reserve window has strictly
// more left than the reserve. An unknown window follows the policy's
// unknown_quota. It runs under the selection locks: no I/O, no blocking.
func (g *Gate) AllowAccount(auth *coreauth.Auth) bool {
	if g == nil {
		return true
	}
	_, reason := judge(g.policy, auth.Provider, g.readings.Quota(auth), g.now())
	return reason == ""
}

// judge applies the reserve rule to one account. reason is empty when the
// policy allows the account, else "below_reserve:<window>" or
// "unknown_quota_denied:<window>" for the first window that blocks it.
// usableAt is when every blocking window has reset, zero when a blocking
// window has no reset time.
func judge(policy Policy, provider string, quota coreauth.QuotaState, now time.Time) (usableAt time.Time, reason string) {
	noResetTime := false
	for _, r := range policy.Reserves {
		reading := ReadWindow(provider, quota, r.Window, r.MinLeftPercent, now)
		var why string
		switch {
		case !reading.Known && policy.denyUnknown():
			why, noResetTime = "unknown_quota_denied:"+string(r.Window), true
		case !reading.Known || reading.LeftPercent > float64(r.MinLeftPercent):
			continue
		default:
			why = "below_reserve:" + string(r.Window)
			if reading.ResetAt.IsZero() {
				noResetTime = true
			} else if reading.ResetAt.After(usableAt) {
				usableAt = reading.ResetAt
			}
		}
		if reason == "" {
			reason = why
		}
	}
	if noResetTime || reason == "" {
		usableAt = time.Time{}
	}
	return usableAt, reason
}

// Refusal turns CPA's "no account available" error into a 429 when the gate
// blocked an account that could have served the request. Its message names
// the blocked account that frees up first, with its weekly and five-hour
// windows in the server's local time. format is the request's source format,
// the value the selector reads from the execution options: a decisions
// request counts only accounts that serve the model on /v1/decisions, so it
// never waits for an account that couldn't serve it. It returns nil when
// CPA's own error should stand.
func (g *Gate) Refusal(err error, format sdktranslator.Format, providers []string, model string) *interfaces.ErrorMessage {
	if g == nil || err == nil || g.accounts == nil || !noAccountLeft(err) {
		return nil
	}
	now := g.now()
	var earliest time.Time
	var first *coreauth.Auth // the blocked account that frees up first
	blockedCount := 0
	for _, auth := range g.accounts(providers, model) {
		if format == sdktranslator.FormatOpenAIDecisions && !auth.ServesDecisions(model) {
			continue
		}
		usableAt, reason := judge(g.policy, auth.Provider, g.readings.Quota(auth), now)
		if reason == "" {
			continue
		}
		blockedCount++
		if first == nil {
			first = auth
		}
		if !usableAt.IsZero() && (earliest.IsZero() || usableAt.Before(earliest)) {
			earliest, first = usableAt, auth
		}
	}
	if blockedCount == 0 {
		return nil
	}
	if retry := errorRetryAfter(err); retry > 0 {
		if at := now.Add(retry); earliest.IsZero() || at.Before(earliest) {
			earliest = at
		}
	}
	message := fmt.Sprintf("no account is available to this API key for %s: %s at or below its %s.",
		model, countAccounts(blockedCount), g.describeReserves())
	windows, limits := accountWindows(first.Provider, g.readings.Quota(first), now)
	if windows != "" {
		subject := "That account"
		if blockedCount > 1 {
			subject = "The first to free up"
		}
		message += fmt.Sprintf(" %s has %s.", subject, windows)
	}
	var retryAfter time.Duration
	if !earliest.IsZero() {
		message += fmt.Sprintf(" Try again at %s.", localTime(earliest))
		retryAfter = earliest.Sub(now)
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
	}
	codex := format == sdktranslator.FormatOpenAIResponse || format == sdktranslator.FormatCodex
	errType, code := "rate_limit_error", "key_reserve_exhausted"
	if codex {
		// Codex shows the message of a 429 usage_limit_reached with code
		// spend_limit_reached and never retries it. Any other 429 it retries
		// after Retry-After, which can be days, without showing the message.
		errType, code = "usage_limit_reached", "spend_limit_reached"
	}
	refusal := newRefusal(http.StatusTooManyRequests, errType, code, message, retryAfter)
	refusal.Error.(*refusalError).reserve = true
	if codex {
		// Codex shows these as the limits left; the Responses WebSocket
		// builds its error event's headers from Addon.
		for name, values := range limits {
			refusal.Headers[name] = values
		}
		refusal.Addon = limits
	}
	return refusal
}

// accountWindows describes the account's weekly and five-hour windows that
// have a reading with a reset ahead, as "15% of its weekly limit left until
// it resets at <local time>", and gives them as Codex limit headers: five
// hours in the primary slot and the week in the secondary, as on a Codex
// account. A reading older than freshFor still shows: it is the last one CPA
// has.
func accountWindows(provider string, quota coreauth.QuotaState, now time.Time) (string, http.Header) {
	var parts []string
	headers := http.Header{}
	for _, w := range []struct {
		window     Window
		name, slot string
		length     time.Duration
	}{
		{WindowWeekly, "weekly", "Secondary", 7 * 24 * time.Hour},
		{WindowFiveHour, "five-hour", "Primary", 5 * time.Hour},
	} {
		reading := ReadWindow(provider, quota, w.window, 0, now)
		if reading.ObservedAt.IsZero() || !reading.ResetAt.After(now) {
			continue
		}
		parts = append(parts, fmt.Sprintf("%.0f%% of its %s limit left until it resets at %s",
			reading.LeftPercent, w.name, localTime(reading.ResetAt)))
		keyspend.CodexWindowHeaders(headers, w.slot, 100-reading.LeftPercent, w.length, reading.ResetAt)
	}
	return strings.Join(parts, ", and "), headers
}

// localTime is t in the server's time zone (TZ), the one its users live in.
func localTime(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04 MST")
}

// IsReserveRefusal reports whether err is a reserve refusal (Gate.Refusal),
// whose limit headers are the blocked account's, not the key's.
func IsReserveRefusal(err error) bool {
	var refusal *refusalError
	return errors.As(err, &refusal) && refusal.reserve
}

func countAccounts(n int) string {
	if n == 1 {
		return "1 account is"
	}
	return strconv.Itoa(n) + " accounts are"
}

func (g *Gate) describeReserves() string {
	parts := make([]string, 0, len(g.policy.Reserves))
	for _, r := range g.policy.Reserves {
		name := "weekly"
		if r.Window == WindowFiveHour {
			name = "five-hour"
		}
		parts = append(parts, fmt.Sprintf("%d%% %s", r.MinLeftPercent, name))
	}
	text := strings.Join(parts, " or ") + " reserve"
	if g.policy.denyUnknown() {
		text += ", or reports no quota"
	}
	return text
}

// noAccountLeft reports whether a selection error means "no account left":
// auth_not_found, auth_unavailable, or the decisions selector's 404
// model_not_found. A model cooldown or a scheduler plugin's own decision is
// not one.
func noAccountLeft(err error) bool {
	if coreauth.IsExplicitSchedulerRejection(err) {
		return false
	}
	var cooldown interface{ IsModelCooldown() bool }
	if errors.As(err, &cooldown) && cooldown != nil && cooldown.IsModelCooldown() {
		return false
	}
	var authErr *coreauth.Error
	if !errors.As(err, &authErr) || authErr == nil {
		return false
	}
	switch code := strings.TrimSpace(authErr.Code); code {
	case "auth_not_found", "auth_unavailable":
		return true
	case "model_not_found":
		return authErr.HTTPStatus == http.StatusNotFound
	}
	return false
}

func errorRetryAfter(err error) time.Duration {
	raw := strings.TrimSpace(coreauth.SafeResponseHeaders(err).Get("Retry-After"))
	seconds, errParse := strconv.ParseInt(raw, 10, 64)
	if errParse != nil || seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

func unavailable() *interfaces.ErrorMessage {
	return newRefusal(http.StatusServiceUnavailable, "server_error", "key_policy_unavailable",
		"API key policies are unavailable; the operator must repair the key policy file", 0)
}

type refusalBody struct {
	Error refusalDetail `json:"error"`
}

type refusalDetail struct {
	Type      string `json:"type"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// refusalError is a refusal's error value. Its text is the JSON body, so a
// path that rebuilds the body from the error (the Responses WebSocket) keeps
// the code. It reports itself as an explicit rejection, a deliberate local
// decision like a scheduler plugin's, so the WebSocket sends it as an error
// event instead of closing as if the upstream had dropped.
type refusalError struct {
	status  int
	body    []byte
	reserve bool // set by Gate.Refusal
}

func (e *refusalError) Error() string                      { return string(e.body) }
func (e *refusalError) StatusCode() int                    { return e.status }
func (e *refusalError) IsExplicitSchedulerRejection() bool { return true }

// newRefusal builds a direct error response with the same body on every protocol.
func newRefusal(status int, errType, code, message string, retryAfter time.Duration) *interfaces.ErrorMessage {
	body, _ := json.Marshal(refusalBody{Error: refusalDetail{
		Type: errType, Code: code, Message: message,
		Retryable: status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable,
	}})
	headers := http.Header{"Content-Type": []string{"application/json"}}
	if retryAfter > 0 {
		headers.Set("Retry-After", strconv.FormatInt(int64(math.Ceil(retryAfter.Seconds())), 10))
	}
	return &interfaces.ErrorMessage{
		StatusCode:     status,
		Error:          &refusalError{status: status, body: body},
		DirectResponse: true,
		Body:           body,
		Headers:        headers,
	}
}
