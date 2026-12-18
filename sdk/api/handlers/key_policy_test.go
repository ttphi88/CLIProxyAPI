package handlers

// Phi's fork: client-key policy hooks in the execution handlers.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	keyPolicyGuest = "kp-guest"
	keyPolicyOwner = "kp-owner"
	keyPolicyModel = "kp-allowed-model"
	keyPolicyOther = "kp-other-model"
)

// keyPolicyExecutor counts upstream calls and answers with the account ID.
type keyPolicyExecutor struct {
	mu    sync.Mutex
	calls int
}

func (e *keyPolicyExecutor) called() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func (e *keyPolicyExecutor) Identifier() string { return "codex" }
func (e *keyPolicyExecutor) Execute(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	return coreexecutor.Response{Payload: []byte(`{"auth":"` + auth.ID + `"}`)}, nil
}
func (e *keyPolicyExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	resp, _ := e.Execute(ctx, auth, req, opts)
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: resp.Payload}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}
func (e *keyPolicyExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}
func (e *keyPolicyExecutor) CountTokens(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	return e.Execute(ctx, auth, req, opts)
}
func (e *keyPolicyExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// newKeyPolicyHandler: one codex account serving both models with
// leftPercent of its week left, resetting in 40 hours. The guest key may call
// keyPolicyModel only and has a 20% weekly reserve; the owner has no policy.
func newKeyPolicyHandler(t *testing.T, leftPercent int) (*BaseAPIHandler, *keyPolicyExecutor, time.Time) {
	t.Helper()
	executor := &keyPolicyExecutor{}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(executor)
	reset := time.Now().Add(40 * time.Hour).Truncate(time.Second)
	id := "kp-account-" + t.Name()
	registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: keyPolicyModel}, {ID: keyPolicyOther}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	quota := coreauth.QuotaState{ObservedAt: time.Now(), Signals: map[string]string{
		"X-Codex-Primary-Used-Percent":   strconv.Itoa(100 - leftPercent),
		"X-Codex-Primary-Window-Minutes": "10080",
		"X-Codex-Primary-Reset-At":       strconv.FormatInt(reset.Unix(), 10),
	}}
	if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive, Quota: quota}); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "key-policies.json")
	if err := os.WriteFile(path, []byte(`{"schema":1,"keys":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := keypolicy.OpenStore(path)
	policy := keypolicy.Policy{
		Models:   keypolicy.ModelRule{Mode: keypolicy.ModelsAllowlist, Allow: []string{keyPolicyModel}},
		Reserves: []keypolicy.Reserve{{Window: keypolicy.WindowWeekly, MinLeftPercent: 20}},
	}
	if _, err := store.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey(keyPolicyGuest)}, policy, 0); err != nil {
		t.Fatal(err)
	}
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	handler.KeyPolicy = keypolicy.NewEnforcer(store, nil)
	return handler, executor, reset
}

func refusalCode(t *testing.T, msg *interfaces.ErrorMessage) string {
	t.Helper()
	if msg == nil {
		t.Fatal("want a refusal, got success")
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(msg.Body, &body); err != nil {
		t.Fatalf("refusal body %q (status %d, error %v): %v", msg.Body, msg.StatusCode, msg.Error, err)
	}
	return body.Error.Code
}

type keyPolicyPath func(h *BaseAPIHandler, ctx context.Context, model string) *interfaces.ErrorMessage

var keyPolicyPaths = map[string]keyPolicyPath{
	"execute": func(h *BaseAPIHandler, ctx context.Context, model string) *interfaces.ErrorMessage {
		_, _, errMsg := h.ExecuteWithAuthManager(ctx, "openai", model, []byte(`{"model":"`+model+`"}`), "")
		return errMsg
	},
	"count": func(h *BaseAPIHandler, ctx context.Context, model string) *interfaces.ErrorMessage {
		_, _, errMsg := h.ExecuteCountWithAuthManager(ctx, "openai", model, []byte(`{"model":"`+model+`"}`), "")
		return errMsg
	},
	"stream": func(h *BaseAPIHandler, ctx context.Context, model string) *interfaces.ErrorMessage {
		data, _, errs := h.ExecuteStreamWithAuthManager(ctx, "openai", model, []byte(`{"model":"`+model+`"}`), "")
		if data != nil {
			for range data {
			}
		}
		var last *interfaces.ErrorMessage
		for msg := range errs {
			if msg != nil {
				last = msg
			}
		}
		return last
	},
}

func TestKeyPolicyRefusesDisallowedModelBeforeAnyAccount(t *testing.T) {
	for name, run := range keyPolicyPaths {
		t.Run(name, func(t *testing.T) {
			handler, executor, _ := newKeyPolicyHandler(t, 80)
			guest := coreusage.WithAPIKey(context.Background(), keyPolicyGuest)
			errMsg := run(handler, guest, keyPolicyOther)
			if code := refusalCode(t, errMsg); code != "model_not_found" || errMsg.StatusCode != http.StatusForbidden {
				t.Fatalf("disallowed model: %d %s, want 403 model_not_found", errMsg.StatusCode, code)
			}
			if executor.called() != 0 {
				t.Fatalf("upstream called %d times for a refused model", executor.called())
			}
			if errMsg := run(handler, guest, keyPolicyModel); errMsg != nil {
				t.Fatalf("allowed model refused: %+v", errMsg)
			}
			owner := coreusage.WithAPIKey(context.Background(), keyPolicyOwner)
			if errMsg := run(handler, owner, keyPolicyOther); errMsg != nil {
				t.Fatalf("key without a policy refused: %+v", errMsg)
			}
		})
	}
}

func TestKeyPolicyReserveExhaustedAnswers429(t *testing.T) {
	for name, run := range keyPolicyPaths {
		t.Run(name, func(t *testing.T) {
			// 15% of the week left, at or below the guest's 20% reserve.
			handler, executor, reset := newKeyPolicyHandler(t, 15)
			errMsg := run(handler, coreusage.WithAPIKey(context.Background(), keyPolicyGuest), keyPolicyModel)
			if code := refusalCode(t, errMsg); code != "key_reserve_exhausted" || errMsg.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("reserve exhausted: %d %s, want 429 key_reserve_exhausted", errMsg.StatusCode, code)
			}
			retryAfter, _ := strconv.ParseInt(errMsg.Headers.Get("Retry-After"), 10, 64)
			if want := time.Until(reset).Seconds(); float64(retryAfter) < want-5 || float64(retryAfter) > want+5 {
				t.Fatalf("Retry-After = %d, want about %.0f (the account's weekly reset)", retryAfter, want)
			}
			if executor.called() != 0 {
				t.Fatal("upstream called for a key whose reserve refuses the only account")
			}
			if errMsg := run(handler, coreusage.WithAPIKey(context.Background(), keyPolicyOwner), keyPolicyModel); errMsg != nil {
				t.Fatalf("key without a policy refused the same account: %+v", errMsg)
			}
		})
	}
}

func TestKeyPolicyFiltersModelListsAndDuplex(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler, _, _ := newKeyPolicyHandler(t, 80)
	request := func(key string) (*gin.Context, *httptest.ResponseRecorder) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		c.Request = req.WithContext(coreusage.WithAPIKey(req.Context(), key))
		return c, rec
	}
	list := []byte(`{"object":"list","data":[{"id":"` + keyPolicyModel + `"},{"id":"` + keyPolicyOther + `"}]}`)

	c, rec := request(keyPolicyGuest)
	handler.WriteModelListResponse(c, "openai", list)
	if want := `{"object":"list","data":[{"id":"` + keyPolicyModel + `"}]}`; rec.Body.String() != want {
		t.Fatalf("guest list = %s, want %s", rec.Body.String(), want)
	}
	c, rec = request(keyPolicyGuest)
	c.Set(ModelDetailIDContextKey, keyPolicyOther)
	handler.WriteModelListResponse(c, "openai", list)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("guest detail for a hidden model = %d, want 404", rec.Code)
	}
	c, rec = request(keyPolicyOwner)
	handler.WriteModelListResponse(c, "openai", list)
	if rec.Body.String() != string(list) {
		t.Fatalf("owner list = %s, want it unfiltered", rec.Body.String())
	}

	guestCtx, _ := request(keyPolicyGuest)
	ownerCtx, _ := request(keyPolicyOwner)
	if !handler.KeyPolicyRefusesDuplex(guestCtx) || handler.KeyPolicyRefusesDuplex(ownerCtx) {
		t.Fatal("duplex must be refused for the guest (policy) and kept for the owner (none)")
	}
	if handler.KeyPolicyAllowsModel(guestCtx, keyPolicyOther) || !handler.KeyPolicyAllowsModel(ownerCtx, keyPolicyOther) {
		t.Fatal("model visibility does not follow the policy")
	}
}

// TestKeyPolicyRefusesARepeatedModelField: the check reads the first "model"
// key, while an upstream parser may read the last one; a body that names the
// model twice is refused before any account is touched (review r1, F1).
func TestKeyPolicyRefusesARepeatedModelField(t *testing.T) {
	bodies := []string{
		`{"model":"` + keyPolicyModel + `","input":"x","stream":false,"model":"` + keyPolicyOther + `"}`,
		`{"model":"` + keyPolicyModel + `","input":"x","\u006dodel":"` + keyPolicyOther + `"}`,
	}
	run := map[string]func(h *BaseAPIHandler, ctx context.Context, body []byte) *interfaces.ErrorMessage{
		"execute": func(h *BaseAPIHandler, ctx context.Context, body []byte) *interfaces.ErrorMessage {
			_, _, errMsg := h.ExecuteWithAuthManager(ctx, "openai-response", keyPolicyModel, body, "")
			return errMsg
		},
		"stream": func(h *BaseAPIHandler, ctx context.Context, body []byte) *interfaces.ErrorMessage {
			data, _, errs := h.ExecuteStreamWithAuthManager(ctx, "openai-response", keyPolicyModel, body, "")
			if data != nil {
				for range data {
				}
			}
			var last *interfaces.ErrorMessage
			for msg := range errs {
				if msg != nil {
					last = msg
				}
			}
			return last
		},
	}
	for name, call := range run {
		for i, body := range bodies {
			t.Run(name+"/"+strconv.Itoa(i), func(t *testing.T) {
				handler, executor, _ := newKeyPolicyHandler(t, 80)
				errMsg := call(handler, coreusage.WithAPIKey(context.Background(), keyPolicyGuest), []byte(body))
				if errMsg == nil || errMsg.StatusCode != http.StatusBadRequest {
					t.Fatalf("body %s: %+v, want 400", body, errMsg)
				}
				if executor.called() != 0 {
					t.Fatalf("upstream called %d times for a body naming the model twice", executor.called())
				}
			})
		}
	}
}

// TestKeyPolicyReserveRefusalDropsKeyLimitHeaders: spend admission wrote the
// key's limit headers before the account pick; the reserve refusal removes
// them, because Claude Code shows such headers as the reason and hides the
// refusal's message. Other headers stay.
func TestKeyPolicyReserveRefusalDropsKeyLimitHeaders(t *testing.T) {
	handler, _, _ := newKeyPolicyHandler(t, 15)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	header := ginCtx.Writer.Header()
	header.Set("Anthropic-Ratelimit-Unified-7d-Reset", "1")
	header.Set("Anthropic-Ratelimit-Unified-Status", "allowed")
	header.Set("X-Codex-Secondary-Reset-At", "1")
	header.Set("X-Request-Id", "kept")
	ctx := context.WithValue(coreusage.WithAPIKey(context.Background(), keyPolicyGuest), "gin", ginCtx)
	_, _, errMsg := handler.ExecuteWithAuthManager(ctx, "claude", keyPolicyModel, []byte(`{"model":"`+keyPolicyModel+`"}`), "")
	if code := refusalCode(t, errMsg); code != "key_reserve_exhausted" {
		t.Fatalf("code = %q, want key_reserve_exhausted", code)
	}
	for _, name := range []string{"Anthropic-Ratelimit-Unified-7d-Reset", "Anthropic-Ratelimit-Unified-Status", "X-Codex-Secondary-Reset-At"} {
		if header.Get(name) != "" {
			t.Fatalf("%s = %q after the refusal, want it gone", name, header.Get(name))
		}
	}
	if header.Get("X-Request-Id") != "kept" {
		t.Fatal("the refusal removed a header outside the limit families")
	}
}

// TestKeyPolicyDecisionsReserveAnswers429: the decisions selector reports
// model_not_found when no account was eligible, including when the reserve
// excluded the only decisions-capable one (review r1, F6).
func TestKeyPolicyDecisionsReserveAnswers429(t *testing.T) {
	handler, executor, reset := newKeyPolicyHandler(t, 15)
	id := "kp-account-" + t.Name()
	reg := registry.GetGlobalRegistry()
	reg.UnregisterClient(id)
	reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: keyPolicyModel, SupportsDecisions: true}})
	_, _, errMsg := handler.ExecuteWithAuthManager(coreusage.WithAPIKey(context.Background(), keyPolicyGuest), "openai-decisions", keyPolicyModel, nil, "")
	if errMsg == nil || errMsg.StatusCode != http.StatusTooManyRequests || refusalCode(t, errMsg) != "key_reserve_exhausted" {
		t.Fatalf("decisions below the reserve = %+v, want 429 key_reserve_exhausted", errMsg)
	}
	retryAfter, _ := strconv.ParseInt(errMsg.Headers.Get("Retry-After"), 10, 64)
	if want := time.Until(reset).Seconds(); float64(retryAfter) < want-5 || float64(retryAfter) > want+5 {
		t.Fatalf("Retry-After = %d, want about %.0f", retryAfter, want)
	}
	if executor.called() != 0 {
		t.Fatal("upstream called for a refused decisions request")
	}
}

// TestKeyPolicyDecisionsRefusalCountsOnlyDecisionsAccounts: on /v1/decisions
// the reserve refusal counts only accounts that serve the model there. Here
// the account below the reserve serves the model on other routes only, and
// the decisions account is unavailable, so the guest gets the owner's error
// (review r2, F16).
func TestKeyPolicyDecisionsRefusalCountsOnlyDecisionsAccounts(t *testing.T) {
	handler, executor, _ := newKeyPolicyHandler(t, 15)
	id := "kp-decisions-" + t.Name()
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: keyPolicyModel, SupportsDecisions: true}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	if _, err := handler.AuthManager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusError, Unavailable: true,
		LastError: &coreauth.Error{Code: "unauthorized", Message: "token revoked", HTTPStatus: http.StatusUnauthorized}}); err != nil {
		t.Fatal(err)
	}
	_, _, owner := handler.ExecuteWithAuthManager(coreusage.WithAPIKey(context.Background(), keyPolicyOwner), "openai-decisions", keyPolicyModel, nil, "")
	_, _, guest := handler.ExecuteWithAuthManager(coreusage.WithAPIKey(context.Background(), keyPolicyGuest), "openai-decisions", keyPolicyModel, nil, "")
	if owner == nil || owner.StatusCode < http.StatusInternalServerError {
		t.Fatalf("owner = %+v, want CPA's 5xx for an unavailable decisions account", owner)
	}
	if guest == nil || guest.StatusCode != owner.StatusCode || string(guest.Body) != string(owner.Body) || guest.Headers.Get("Retry-After") != owner.Headers.Get("Retry-After") {
		t.Fatalf("guest = %+v (body %s), want the owner's %d %v (body %s): the account below the reserve can't serve decisions",
			guest, guestBody(guest), owner.StatusCode, owner.Error, owner.Body)
	}
	if executor.called() != 0 {
		t.Fatalf("upstream called %d times", executor.called())
	}
}

// TestKeyPolicyDecisionsKeeps404ForAModelWithoutDecisionsAccounts: a
// decisions request for a model that no account serves on /v1/decisions keeps
// CPA's 404 for a key with a reserve, even when the only account serving the
// model elsewhere is below the reserve. With a forced provider the request
// reaches the decisions selector, whose 404 model_not_found must stand.
func TestKeyPolicyDecisionsKeeps404ForAModelWithoutDecisionsAccounts(t *testing.T) {
	cases := map[string]func(h *BaseAPIHandler, key string) *interfaces.ErrorMessage{
		"no decisions provider": func(h *BaseAPIHandler, key string) *interfaces.ErrorMessage {
			_, _, errMsg := h.ExecuteWithAuthManager(coreusage.WithAPIKey(context.Background(), key), "openai-decisions", keyPolicyModel, nil, "")
			return errMsg
		},
		"forced provider": func(h *BaseAPIHandler, key string) *interfaces.ErrorMessage {
			_, errMsg := h.ExecuteProtocolWithAuthManager(coreusage.WithAPIKey(context.Background(), key), ProtocolExecutionRequest{
				EntryProtocol: "openai-decisions", ExitProtocol: "openai-decisions", ForcedProvider: "codex", Model: keyPolicyModel,
			})
			return errMsg
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			handler, executor, _ := newKeyPolicyHandler(t, 15)
			owner, guest := run(handler, keyPolicyOwner), run(handler, keyPolicyGuest)
			for who, msg := range map[string]*interfaces.ErrorMessage{"owner": owner, "guest": guest} {
				if msg == nil || msg.StatusCode != http.StatusNotFound {
					t.Fatalf("%s = %+v, want 404", who, msg)
				}
				var authErr *coreauth.Error
				if name == "forced provider" && (!errors.As(msg.Error, &authErr) || authErr.Code != "model_not_found") {
					t.Fatalf("%s = %d %v (%T), want the decisions selector's model_not_found", who, msg.StatusCode, msg.Error, msg.Error)
				}
			}
			if guest.Error.Error() != owner.Error.Error() {
				t.Fatalf("guest error %q, want the owner's %q", guest.Error, owner.Error)
			}
			if executor.called() != 0 {
				t.Fatalf("upstream called %d times", executor.called())
			}
		})
	}
}

func guestBody(msg *interfaces.ErrorMessage) string {
	if msg == nil {
		return ""
	}
	return string(msg.Body)
}

// bootstrapFailExecutor fails the stream of the first account before the
// first byte with a 500.
type bootstrapFailExecutor struct{ keyPolicyExecutor }

func (e *bootstrapFailExecutor) ExecuteStream(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Err: &coreauth.Error{Code: "upstream_error", Message: "upstream failed on " + auth.ID, HTTPStatus: http.StatusInternalServerError}}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

// TestKeyPolicyBootstrapRetryKeepsTheOriginal5xx: when an allowed account
// fails before the first byte and the retry finds no account, CPA keeps the
// original 5xx; another account at the reserve must not turn it into 429
// key_reserve_exhausted (review r1, F9).
func TestKeyPolicyBootstrapRetryKeepsTheOriginal5xx(t *testing.T) {
	executor := &bootstrapFailExecutor{}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(executor)
	reset := time.Now().Add(40 * time.Hour)
	for id, left := range map[string]int{"kp-bootstrap-allowed": 80, "kp-bootstrap-reserved": 15} {
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: keyPolicyModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		quota := coreauth.QuotaState{ObservedAt: time.Now(), Signals: map[string]string{
			"X-Codex-Primary-Used-Percent":   strconv.Itoa(100 - left),
			"X-Codex-Primary-Window-Minutes": "10080",
			"X-Codex-Primary-Reset-At":       strconv.FormatInt(reset.Unix(), 10),
		}}
		if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive, Quota: quota}); err != nil {
			t.Fatal(err)
		}
	}
	store := keypolicy.OpenStore(filepath.Join(t.TempDir(), "key-policies.json"))
	if err := store.Replace(keypolicy.Document{Schema: keypolicy.SchemaVersion}); err != nil {
		t.Fatal(err)
	}
	policy := keypolicy.Policy{Models: keypolicy.ModelRule{Mode: keypolicy.ModelsAll}, Reserves: []keypolicy.Reserve{{Window: keypolicy.WindowWeekly, MinLeftPercent: 20}}}
	if _, err := store.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey(keyPolicyGuest)}, policy, 0); err != nil {
		t.Fatal(err)
	}
	cfg := &sdkconfig.SDKConfig{}
	cfg.Streaming.BootstrapRetries = 1
	handler := NewBaseAPIHandlers(cfg, manager)
	handler.KeyPolicy = keypolicy.NewEnforcer(store, nil)

	data, _, errs := handler.ExecuteStreamWithAuthManager(coreusage.WithAPIKey(context.Background(), keyPolicyGuest), "openai", keyPolicyModel, []byte(`{"model":"`+keyPolicyModel+`"}`), "")
	if data != nil {
		for range data {
		}
	}
	var last *interfaces.ErrorMessage
	for msg := range errs {
		if msg != nil {
			last = msg
		}
	}
	if last == nil || last.StatusCode != http.StatusInternalServerError {
		t.Fatalf("stream after a 5xx on the only allowed account = %+v (calls %d), want the original 500", last, executor.called())
	}
}

// TestKeyPolicyShowsAllowedClaudeEncodedModelDetail: the Anthropic-format
// detail route looks the encoded ID up in the filtered list (review r1, F13).
func TestKeyPolicyShowsAllowedClaudeEncodedModelDetail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler, _, _ := newKeyPolicyHandler(t, 80)
	// keyPolicyModel ("kp-allowed-model") and keyPolicyOther ("kp-other-model"), encoded.
	const allowed, other = "claude-fable-5-dd-ledom-dewolla-pk", "claude-fable-5-dd-ledom-rehto-pk"
	list := []byte(`{"data":[{"id":"` + allowed + `","type":"model"},{"id":"` + other + `","type":"model"}],"has_more":false,"first_id":"` + allowed + `","last_id":"` + other + `"}`)
	for id, want := range map[string]int{allowed: http.StatusOK, other: http.StatusNotFound} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodGet, "/v1/models/"+id, nil)
		c.Request = req.WithContext(coreusage.WithAPIKey(req.Context(), keyPolicyGuest))
		c.Set(ModelDetailIDContextKey, id)
		handler.WriteModelListResponse(c, "claude", list)
		if rec.Code != want {
			t.Errorf("guest detail %s = %d %s, want %d", id, rec.Code, rec.Body.String(), want)
		}
	}
}
