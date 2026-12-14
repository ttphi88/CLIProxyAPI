package gemini

// Phi's fork: a key with a weekly limit never sees an account's limit headers,
// on any entry protocol (internal/keypolicy/README.md, "Weekly spend limit").

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// accountHeaders are what a Claude account answers: its own weekly limit and a request ID.
func accountHeaders() http.Header {
	return http.Header{"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.97"}, "X-Codex-Primary-Used-Percent": {"97"}, "X-Request-Id": {"up-1"}}
}

type limitHeadersExecutor struct{}

func (limitHeadersExecutor) Identifier() string { return "ks-gemini-executor" }
func (limitHeadersExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"candidates":[]}`), Headers: accountHeaders()}, nil
}
func (limitHeadersExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"candidates":[]}`)}
	close(chunks)
	return &coreexecutor.StreamResult{Headers: accountHeaders(), Chunks: chunks}, nil
}
func (limitHeadersExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	return a, nil
}
func (limitHeadersExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"totalTokens":1}`), Headers: accountHeaders()}, nil
}
func (limitHeadersExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func TestCappedKeyOnAGeminiRouteGetsNoAccountLimitHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(limitHeadersExecutor{})
	auth := &coreauth.Auth{ID: "ks-gemini-auth", Provider: "ks-gemini-executor", Status: coreauth.StatusActive}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "ks-gemini-model"}})
	defer registry.GetGlobalRegistry().UnregisterClient(auth.ID)

	dir := t.TempDir()
	policyPath := filepath.Join(dir, "key-policies.json")
	if err := os.WriteFile(policyPath, []byte(`{"schema":1,"keys":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := keypolicy.OpenStore(policyPath)
	for key, policy := range map[string]keypolicy.Policy{
		"ks-capped": {Models: keypolicy.ModelRule{Mode: keypolicy.ModelsAll}, WeeklyLimit: &keypolicy.WeeklyLimit{USD: 5}},
		"ks-free":   {Models: keypolicy.ModelRule{Mode: keypolicy.ModelsAll}},
	} {
		if _, err := store.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey(key)}, policy, 0); err != nil {
			t.Fatal(err)
		}
	}
	meter, err := keyspend.Open(filepath.Join(dir, keyspend.File))
	if err != nil {
		t.Fatal(err)
	}
	if err = meter.SetPrices(keyspend.PriceBookDoc{Version: "v1", Models: map[string]keyspend.ModelPrice{
		"ks-gemini-model": {Tariff: keyspend.Tariff{Rates: keyspend.Rates{Input: 1, Output: 2}}}}}); err != nil {
		t.Fatal(err)
	}
	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: true}, manager)
	base.KeyPolicy = keypolicy.NewEnforcer(store, nil).WithMeter(meter)
	h := NewGeminiAPIHandler(base)

	for _, method := range []string{"generateContent", "streamGenerateContent", "countTokens"} {
		for key, wantAccount := range map[string]bool{"ks-capped": false, "ks-free": true} {
			router := gin.New()
			router.Use(func(c *gin.Context) { // as CPA's auth middleware does
				c.Set("userApiKey", key)
				c.Request = c.Request.WithContext(coreusage.WithAPIKey(c.Request.Context(), key))
			})
			router.POST("/v1beta/models/*action", h.GeminiHandler)
			req := httptest.NewRequest(http.MethodPost, "/v1beta/models/ks-gemini-model:"+method, strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s: %d %s", key, method, rec.Code, rec.Body)
			}
			got := rec.Header()
			if hasAccount := got.Get("Anthropic-Ratelimit-Unified-7d-Utilization") != "" || got.Get("X-Codex-Primary-Used-Percent") != ""; hasAccount != wantAccount {
				t.Errorf("%s %s: account limit headers present=%v, want %v (headers %v)", key, method, hasAccount, wantAccount, got)
			}
			if got.Get("X-Request-Id") != "up-1" {
				t.Errorf("%s %s: X-Request-Id %q, want the upstream's up-1", key, method, got.Get("X-Request-Id"))
			}
		}
	}
}
