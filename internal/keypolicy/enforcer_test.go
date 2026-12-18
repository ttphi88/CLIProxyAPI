package keypolicy

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	guestKey = "guest-key"
	ownerKey = "owner-key"
)

// newTestEnforcer stores guestPolicy (gpt-6-luna only, 20% weekly reserve)
// for guestKey and nothing for ownerKey.
func newTestEnforcer(t *testing.T, policy Policy) *Enforcer {
	t.Helper()
	store := OpenStore(writePolicyFile(t, emptyDocument))
	if _, err := store.Put(PolicyID{Hash: HashKey(guestKey)}, policy, 0); err != nil {
		t.Fatal(err)
	}
	e := NewEnforcer(store, nil)
	e.now = func() time.Time { return testNow }
	return e
}

type refusalJSON struct {
	Error struct {
		Type      string `json:"type"`
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	} `json:"error"`
}

func decodeRefusal(t *testing.T, msg *interfaces.ErrorMessage) refusalJSON {
	t.Helper()
	if msg == nil || !msg.DirectResponse {
		t.Fatalf("refusal = %+v, want a direct response", msg)
	}
	var body refusalJSON
	if err := json.Unmarshal(msg.Body, &body); err != nil {
		t.Fatalf("refusal body %q: %v", msg.Body, err)
	}
	return body
}

func TestNilEnforcerEnforcesNothing(t *testing.T) {
	var e *Enforcer
	if gate, refusal := e.Admit(guestKey, "anything", nil, nil); gate != nil || refusal != nil {
		t.Fatal("nil enforcer refused a request")
	}
	if e.AdmitRoute(guestKey, "/v1/images/generations") != nil {
		t.Fatal("nil enforcer refused a route")
	}
	if NewEnforcer(nil, nil) != nil {
		t.Fatal("NewEnforcer(nil, nil) must be nil")
	}
}

func TestAdmitChecksTheRequestedModel(t *testing.T) {
	e := newTestEnforcer(t, guestPolicy)
	gate, refusal := e.Admit(guestKey, "claude-opus-5-5", nil, nil)
	if gate != nil || refusal == nil || refusal.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed model: gate %v refusal %+v, want 403", gate, refusal)
	}
	body := decodeRefusal(t, refusal)
	// Codex never retries model_not_found; it retries a 403 with any other code.
	if body.Error.Code != "model_not_found" || body.Error.Type != "permission_error" || body.Error.Retryable {
		t.Fatalf("refusal body = %+v", body)
	}
	if gate, refusal := e.Admit(guestKey, "gpt-6-luna", nil, nil); refusal != nil || gate == nil {
		t.Fatalf("allowed model with a reserve: gate %v refusal %+v, want a gate", gate, refusal)
	}
	if gate, refusal := e.Admit(ownerKey, "claude-opus-5-5", nil, nil); gate != nil || refusal != nil {
		t.Fatal("a key without a policy was limited")
	}
	if gate, refusal := e.Admit("", "claude-opus-5-5", nil, nil); gate != nil || refusal != nil {
		t.Fatal("a request without a key was limited")
	}
	modelsOnly := newTestEnforcer(t, Policy{Models: ModelRule{Mode: ModelsAllowlist, Allow: []string{"gpt-6-luna"}}})
	if gate, refusal := modelsOnly.Admit(guestKey, "gpt-6-luna", nil, nil); gate != nil || refusal != nil {
		t.Fatal("a policy without reserves needs no gate")
	}
}

func TestAdmitRoute(t *testing.T) {
	e := newTestEnforcer(t, guestPolicy)
	for _, route := range []string{"/v1/chat/completions", "/v1/models/*model", "/backend-api/codex/responses", "/v1beta/models/*action"} {
		if refusal := e.AdmitRoute(guestKey, route); refusal != nil {
			t.Errorf("model route %s refused", route)
		}
	}
	refusal := e.AdmitRoute(guestKey, "/v1/images/generations")
	if refusal == nil || refusal.StatusCode != http.StatusForbidden || decodeRefusal(t, refusal).Error.Code != "route_not_allowed" {
		t.Fatalf("image route: %+v, want 403 route_not_allowed", refusal)
	}
	if e.AdmitRoute(ownerKey, "/v1/images/generations") != nil {
		t.Fatal("a key without a policy was refused a route")
	}
}

func TestBrokenStoreRefusesEveryKey(t *testing.T) {
	e := NewEnforcer(OpenStore(writePolicyFile(t, "")), nil)
	for _, refusal := range []*interfaces.ErrorMessage{
		e.AdmitRoute(ownerKey, "/v1/chat/completions"),
		func() *interfaces.ErrorMessage { _, r := e.Admit(ownerKey, "m", nil, nil); return r }(),
	} {
		if refusal == nil || refusal.StatusCode != http.StatusServiceUnavailable || decodeRefusal(t, refusal).Error.Code != "key_policy_unavailable" {
			t.Fatalf("broken store: %+v, want 503 key_policy_unavailable", refusal)
		}
	}
	if !e.HasPolicy(ownerKey) {
		t.Fatal("a broken store must count as a policy so callers fail closed")
	}
}

func TestFilterModelList(t *testing.T) {
	e := newTestEnforcer(t, Policy{Models: ModelRule{Mode: ModelsAllowlist, Allow: []string{"gpt-6-luna", "claude-sonnet-*"}}})
	for _, tc := range []struct{ name, in, want string }{
		{"openai", `{"object":"list","data":[{"id":"gpt-6-luna","object":"model"},{"id":"gpt-6-sol","object":"model"}]}`,
			`{"object":"list","data":[{"id":"gpt-6-luna","object":"model"}]}`},
		{"claude paging", `{"data":[{"id":"claude-opus-5-5"},{"id":"claude-sonnet-5-5"},{"id":"claude-sonnet-4-6"}],"has_more":false,"first_id":"claude-opus-5-5","last_id":"claude-sonnet-4-6"}`,
			`{"data":[{"id":"claude-sonnet-5-5"},{"id":"claude-sonnet-4-6"}],"has_more":false,"first_id":"claude-sonnet-5-5","last_id":"claude-sonnet-4-6"}`},
		{"claude empty", `{"data":[{"id":"claude-opus-5-5"}],"has_more":false,"first_id":"claude-opus-5-5","last_id":"claude-opus-5-5"}`,
			`{"data":[],"has_more":false,"first_id":null,"last_id":null}`},
		{"gemini", `{"models":[{"name":"models/gemini-3-pro"},{"name":"models/gpt-6-luna"}]}`,
			`{"models":[{"name":"models/gpt-6-luna"}]}`},
		// Codex merges this list into the models it ships with by slug, so a
		// blocked model stays in the list, hidden, to replace Codex's own copy.
		{"codex client", `{"models":[{"slug":"gpt-6-luna","visibility":"list","x":1},{"slug":"gpt-6-sol","visibility":"list","y":2},{"slug":"gpt-6-astra"}]}`,
			`{"models":[{"slug":"gpt-6-luna","visibility":"list","x":1},{"slug":"gpt-6-sol","visibility":"hide","y":2},{"slug":"gpt-6-astra","visibility":"hide"}]}`},
		{"unknown shape", `{"something":[{"id":"gpt-6-sol"}]}`, `{"something":[{"id":"gpt-6-sol"}]}`},
	} {
		if got := string(e.FilterModelList(guestKey, []byte(tc.in))); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
	in := `{"data":[{"id":"gpt-6-sol"}]}`
	if got := string(e.FilterModelList(ownerKey, []byte(in))); got != in {
		t.Errorf("a key without a policy saw a filtered list: %s", got)
	}
}

// gateAccounts: claude-a at 15% weekly left (blocked by a 20% reserve),
// claude-b at 50%, codex-c with no data.
func gateAccounts() (a, b, c *coreauth.Auth, resetA time.Time) {
	resetA = testNow.Add(42 * time.Hour)
	far := testNow.Add(100 * time.Hour)
	a = account("claude", testNow.Add(-time.Minute), claudeSignals("0.85", "0", resetA, far))
	a.ID = "claude-a"
	b = account("claude", testNow.Add(-time.Minute), claudeSignals("0.50", "0", far, far))
	b.ID = "claude-b"
	c = account("codex", time.Time{}, nil)
	c.ID = "codex-c"
	return a, b, c, resetA
}

func TestGateAllowAccount(t *testing.T) {
	a, b, c, _ := gateAccounts()
	gate := &Gate{policy: guestPolicy, now: func() time.Time { return testNow }}
	if gate.AllowAccount(a) || !gate.AllowAccount(b) || !gate.AllowAccount(c) {
		t.Fatalf("20%% reserve: a(15%% left)=%v b(50%%)=%v c(unknown)=%v, want false true true",
			gate.AllowAccount(a), gate.AllowAccount(b), gate.AllowAccount(c))
	}
	exact := account("claude", testNow, claudeSignals("0.80", "0", testNow.Add(time.Hour), testNow.Add(time.Hour)))
	if gate.AllowAccount(exact) {
		t.Fatal("an account with exactly the reserve left (20%) must be refused")
	}
	deny := guestPolicy
	deny.UnknownQuota = UnknownDeny
	if (&Gate{policy: deny, now: gate.now}).AllowAccount(c) {
		t.Fatal("unknown_quota deny allowed an account without data")
	}
	var nilGate *Gate
	if !nilGate.AllowAccount(a) {
		t.Fatal("a nil gate must allow every account")
	}
}

type retryAfterError struct {
	base  *coreauth.Error
	after string
}

func (e retryAfterError) Error() string { return e.base.Error() }
func (e retryAfterError) Unwrap() error { return e.base }
func (e retryAfterError) SafeResponseHeaders() http.Header {
	return http.Header{"Retry-After": []string{e.after}}
}

func TestLocalTime(t *testing.T) {
	saigon, err := time.LoadLocation("Asia/Ho_Chi_Minh")
	if err != nil {
		t.Skip("no time zone data:", err)
	}
	saved := time.Local
	time.Local = saigon
	defer func() { time.Local = saved }()
	if got := localTime(time.Date(2026, 12, 19, 4, 32, 59, 0, time.UTC)); got != "2026-12-19 11:32 +07" {
		t.Fatalf("localTime = %q, want 2026-12-19 11:32 +07", got)
	}
}

func TestGateRefusal(t *testing.T) {
	a, b, c, resetA := gateAccounts()
	noAccount := &coreauth.Error{Code: "auth_not_found", Message: "no auth available"}
	list := func(accts ...*coreauth.Auth) AccountLister {
		return func([]string, string) []*coreauth.Auth { return accts }
	}
	newGate := func(p Policy, accts ...*coreauth.Auth) *Gate {
		return &Gate{policy: p, now: func() time.Time { return testNow }, accounts: list(accts...)}
	}

	refusal := newGate(guestPolicy, a, c).Refusal(noAccount, sdktranslator.FormatOpenAI, []string{"claude"}, "gpt-6-luna")
	if refusal == nil || refusal.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("refusal = %+v, want 429", refusal)
	}
	body := decodeRefusal(t, refusal)
	// resetA is 42 hours after testNow: 151200 seconds.
	if body.Error.Code != "key_reserve_exhausted" || !body.Error.Retryable || refusal.Headers.Get("Retry-After") != "151200" {
		t.Fatalf("refusal = %+v Retry-After %q, want key_reserve_exhausted with Retry-After 151200", body, refusal.Headers.Get("Retry-After"))
	}
	wantMessage := "no account is available to this API key for gpt-6-luna: 1 account is at or below its 20% weekly reserve. " +
		"That account has 15% of its weekly limit left until it resets at " + localTime(resetA) +
		", and 100% of its five-hour limit left until it resets at " + localTime(testNow.Add(100*time.Hour)) +
		". Try again at " + localTime(resetA) + "."
	if body.Error.Message != wantMessage {
		t.Fatalf("message\n%q\nwant\n%q", body.Error.Message, wantMessage)
	}
	if body.Error.Type != "rate_limit_error" || refusal.Headers.Get("X-Codex-Secondary-Reset-At") != "" || refusal.Addon != nil {
		t.Fatalf("a chat completions refusal = %+v headers %v addon %v, want rate_limit_error without limit headers", body, refusal.Headers, refusal.Addon)
	}
	if !IsReserveRefusal(refusal.Error) || IsReserveRefusal(errors.New("x")) {
		t.Fatal("IsReserveRefusal must report the reserve refusal only")
	}

	// Codex reads usage_limit_reached with code spend_limit_reached, shows the
	// message and doesn't retry; its limit headers are the account's windows.
	codex := newGate(guestPolicy, a, c).Refusal(noAccount, sdktranslator.FormatOpenAIResponse, []string{"claude"}, "gpt-6-luna")
	codexBody := decodeRefusal(t, codex)
	if codexBody.Error.Type != "usage_limit_reached" || codexBody.Error.Code != "spend_limit_reached" || codexBody.Error.Message != wantMessage {
		t.Fatalf("Codex refusal = %+v, want usage_limit_reached spend_limit_reached with the message", codexBody)
	}
	wantLimits := map[string]string{
		"X-Codex-Secondary-Used-Percent":   "85",
		"X-Codex-Secondary-Window-Minutes": "10080",
		"X-Codex-Secondary-Reset-At":       unix(resetA),
		"X-Codex-Primary-Used-Percent":     "0",
		"X-Codex-Primary-Window-Minutes":   "300",
		"X-Codex-Primary-Reset-At":         unix(testNow.Add(100 * time.Hour)),
	}
	for name, want := range wantLimits {
		if codex.Headers.Get(name) != want || codex.Addon.Get(name) != want {
			t.Fatalf("%s = %q (Addon %q), want %q", name, codex.Headers.Get(name), codex.Addon.Get(name), want)
		}
	}
	if codex.Headers.Get("Retry-After") != "151200" || codex.Addon.Get("Content-Type") != "" {
		t.Fatalf("Codex refusal headers %v addon %v, want Retry-After 151200 and no Content-Type in Addon", codex.Headers, codex.Addon)
	}

	// Of two blocked accounts, the message describes the one that frees up first.
	soon := testNow.Add(3 * time.Hour)
	d := account("claude", testNow.Add(-time.Minute), claudeSignals("0.90", "0.40", soon, testNow.Add(2*time.Hour)))
	two := decodeRefusal(t, newGate(guestPolicy, a, d).Refusal(noAccount, sdktranslator.FormatClaude, nil, "m"))
	if !strings.Contains(two.Error.Message, "2 accounts are at or below") ||
		!strings.Contains(two.Error.Message, "The first to free up has 10% of its weekly limit left until it resets at "+localTime(soon)+
			", and 60% of its five-hour limit left until it resets at "+localTime(testNow.Add(2*time.Hour))+". Try again at "+localTime(soon)+".") {
		t.Fatalf("message %q must describe the account that frees up first", two.Error.Message)
	}

	if newGate(guestPolicy, b, c).Refusal(noAccount, sdktranslator.FormatOpenAI, nil, "m") != nil {
		t.Fatal("CPA's own error must stand when the gate blocked no account")
	}
	if newGate(guestPolicy, a).Refusal(errors.New("upstream 500"), sdktranslator.FormatOpenAI, nil, "m") != nil {
		t.Fatal("only no-account selection errors become key_reserve_exhausted")
	}
	var nilGate *Gate
	if nilGate.Refusal(noAccount, sdktranslator.FormatOpenAI, nil, "m") != nil {
		t.Fatal("a nil gate never refuses")
	}

	// Blocked on both windows: usable only when the later of the two resets.
	both := guestPolicy
	both.Reserves = []Reserve{{WindowWeekly, 20}, {WindowFiveHour, 10}}
	twoWindows := account("claude", testNow, claudeSignals("0.90", "0.95", testNow.Add(10*time.Hour), testNow.Add(3*time.Hour)))
	if got := newGate(both, twoWindows).Refusal(noAccount, sdktranslator.FormatOpenAI, nil, "m").Headers.Get("Retry-After"); got != "36000" {
		t.Fatalf("Retry-After = %s, want 36000 (the later 10-hour weekly reset)", got)
	}

	// Another account's cooldown that ends sooner wins.
	sooner := retryAfterError{base: &coreauth.Error{Code: "auth_unavailable"}, after: "60"}
	if got := newGate(guestPolicy, a).Refusal(sooner, sdktranslator.FormatOpenAI, nil, "m").Headers.Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After = %s, want the error's own 60", got)
	}

	// An account refused for unknown quota has no reset time; with no time the header is left out.
	deny := guestPolicy
	deny.UnknownQuota = UnknownDeny
	refusal = newGate(deny, c).Refusal(noAccount, sdktranslator.FormatOpenAI, nil, "m")
	if refusal == nil || refusal.Headers.Get("Retry-After") != "" {
		t.Fatalf("unknown-quota refusal = %+v, want 429 without Retry-After", refusal)
	}
}

// TestFilterModelListKeepsAllowedClaudeEncodedIDs: Anthropic-format lists
// carry non-Claude models as claude-fable-5-dd-<reversed id>, which
// /v1/messages decodes before the model check (review r1, F13).
func TestFilterModelListKeepsAllowedClaudeEncodedIDs(t *testing.T) {
	e := newTestEnforcer(t, Policy{Models: ModelRule{Mode: ModelsAllowlist, Allow: []string{"kp-cheap"}}})
	const cheap, expensive = "claude-fable-5-dd-paehc-pk", "claude-fable-5-dd-evisnepxe-pk"
	body := `{"data":[{"id":"` + cheap + `","type":"model"},{"id":"` + expensive + `","type":"model"}],"has_more":false,"first_id":"` + cheap + `","last_id":"` + expensive + `"}`
	want := `{"data":[{"id":"` + cheap + `","type":"model"}],"has_more":false,"first_id":"` + cheap + `","last_id":"` + cheap + `"}`
	if got := string(e.FilterModelList(guestKey, []byte(body))); got != want {
		t.Fatalf("guest list = %s, want %s", got, want)
	}
}
