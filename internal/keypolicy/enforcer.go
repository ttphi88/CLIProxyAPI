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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
}

// AccountLister returns the enabled accounts of the providers that serve model.
type AccountLister func(providers []string, model string) []*coreauth.Auth

// Enforcer applies the stored policies to requests. A nil Enforcer enforces nothing.
type Enforcer struct {
	store *Store
	now   func() time.Time
}

// NewEnforcer returns nil for a nil store, which turns enforcement off.
func NewEnforcer(store *Store) *Enforcer {
	if store == nil {
		return nil
	}
	return &Enforcer{store: store, now: time.Now}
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
// returns the gate that keeps the request off accounts at or below them.
func (e *Enforcer) Admit(apiKey, requestedModel string, accounts AccountLister) (*Gate, *interfaces.ErrorMessage) {
	policy, ok, refusal := e.policyFor(apiKey)
	if refusal != nil || !ok {
		return nil, refusal
	}
	if !policy.AllowsModel(requestedModel) {
		return nil, newRefusal(http.StatusForbidden, "permission_error", "model_not_allowed",
			fmt.Sprintf("model %q is not allowed for this API key", requestedModel), 0)
	}
	if len(policy.Reserves) == 0 {
		return nil, nil
	}
	return &Gate{policy: policy, now: e.now, accounts: accounts}, nil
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
// Claude's first_id and last_id. An unknown shape passes through: the request
// check, not the list, is the security boundary.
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
		kept := make([]string, 0, len(list.Array()))
		var ids []string
		for _, item := range list.Array() {
			id := modelListID(field, item)
			if id == "" || !allows(id) {
				continue
			}
			kept = append(kept, item.Raw)
			ids = append(ids, id)
		}
		if err := doc.SetRaw(field, "["+strings.Join(kept, ",")+"]"); err != nil {
			log.WithError(err).Warn("key policy: could not filter the model list")
			return []byte(`{"object":"list","data":[]}`)
		}
		if field == "data" && root.Get("first_id").Exists() {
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
	_, reason := judge(g.policy, auth, g.now())
	return reason == ""
}

// judge applies the reserve rule to one account. reason is empty when the
// policy allows the account, else "below_reserve:<window>" or
// "unknown_quota_denied:<window>" for the first window that blocks it.
// usableAt is when every blocking window has reset, zero when a blocking
// window has no reset time.
func judge(policy Policy, auth *coreauth.Auth, now time.Time) (usableAt time.Time, reason string) {
	noResetTime := false
	for _, r := range policy.Reserves {
		reading := ReadWindow(auth, r.Window, r.MinLeftPercent, now)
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

// Refusal turns CPA's "no account available" error into 429
// key_reserve_exhausted when the gate blocked an account that serves the
// model. It returns nil when CPA's own error should stand.
func (g *Gate) Refusal(err error, providers []string, model string) *interfaces.ErrorMessage {
	if g == nil || err == nil || g.accounts == nil || !noAccountError(err) {
		return nil
	}
	now := g.now()
	var earliest time.Time
	blockedCount := 0
	for _, auth := range g.accounts(providers, model) {
		usableAt, reason := judge(g.policy, auth, now)
		if reason == "" {
			continue
		}
		blockedCount++
		if !usableAt.IsZero() && (earliest.IsZero() || usableAt.Before(earliest)) {
			earliest = usableAt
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
	var retryAfter time.Duration
	if !earliest.IsZero() {
		message += fmt.Sprintf(" The earliest resets at %s.", earliest.UTC().Format(time.RFC3339))
		retryAfter = earliest.Sub(now)
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
	}
	return newRefusal(http.StatusTooManyRequests, "rate_limit_error", "key_reserve_exhausted", message, retryAfter)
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

// noAccountError matches the selection errors that mean "no account left",
// not a model cooldown or a scheduler plugin's own decision.
func noAccountError(err error) bool {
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
	code := strings.TrimSpace(authErr.Code)
	return code == "auth_not_found" || code == "auth_unavailable"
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
		Error:          errors.New(message),
		DirectResponse: true,
		Body:           body,
		Headers:        headers,
	}
}
