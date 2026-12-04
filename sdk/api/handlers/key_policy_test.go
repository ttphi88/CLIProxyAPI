package handlers

// Phi's fork: client-key policy hooks in the execution handlers.

import (
	"context"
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
	handler.KeyPolicy = keypolicy.NewEnforcer(store)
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
			if code := refusalCode(t, errMsg); code != "model_not_allowed" || errMsg.StatusCode != http.StatusForbidden {
				t.Fatalf("disallowed model: %d %s, want 403 model_not_allowed", errMsg.StatusCode, code)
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
