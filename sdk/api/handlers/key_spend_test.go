package handlers

// Phi's fork: weekly spend admission's billing models and the header family rule.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const (
	keySpendCapped   = "ks-capped"
	keySpendProvider = "openai-compatible-ks-compat"
)

// keySpendHandler has key ks-capped at a weekly limit and one OpenAI-compatible
// account whose alias "ks-pool" is a pool of two upstream models, and whose
// alias "ks-public(low)" names its own model, apart from "ks-public".
func keySpendHandler(t *testing.T) (*BaseAPIHandler, *coreauth.Auth) {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(&config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "ks-compat",
		Models: []config.OpenAICompatibilityModel{
			{Name: "ks-pool-a", Alias: "ks-pool"},
			{Name: "ks-pool-b", Alias: "ks-pool"},
			{Name: "ks-low-model", Alias: "ks-public(low)"},
			{Name: "ks-base-model", Alias: "ks-public"},
		},
	}}})
	auth, err := manager.Register(coreauth.WithSkipPersist(context.Background()), &coreauth.Auth{ID: "ks-compat-auth", Provider: "openai-compatibility",
		Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": "upstream", "compat_name": "ks-compat"}})
	if err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, keySpendProvider, []*registry.ModelInfo{{ID: "ks-pool"}, {ID: "ks-public"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	path := filepath.Join(t.TempDir(), "key-policies.json")
	if err = os.WriteFile(path, []byte(`{"schema":1,"keys":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := keypolicy.OpenStore(path)
	if _, err = store.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey(keySpendCapped)},
		keypolicy.Policy{Models: keypolicy.ModelRule{Mode: keypolicy.ModelsAll}, WeeklyLimit: &keypolicy.WeeklyLimit{USD: 5}}, 0); err != nil {
		t.Fatal(err)
	}
	meter, err := keyspend.Open(filepath.Join(t.TempDir(), keyspend.File))
	if err != nil {
		t.Fatal(err)
	}
	h := NewBaseAPIHandlers(nil, manager)
	h.KeyPolicy = keypolicy.NewEnforcer(store, nil).WithMeter(meter)
	return h, auth
}

func cappedContext() context.Context {
	return coreusage.WithAPIKey(context.Background(), keySpendCapped)
}

// Admission prices every model of a pool and leaves the pool's rotation to
// execution: the account's next execution still runs the pool's first model.
func TestKeySpendPricesTheWholePoolWithoutRotatingIt(t *testing.T) {
	h, auth := keySpendHandler(t)
	got := h.keySpendBillingModels(cappedContext(), []string{keySpendProvider}, "ks-pool")
	if !slices.Contains(got, "ks-pool-a") || !slices.Contains(got, "ks-pool-b") {
		t.Fatalf("billing models %v, want both pool models", got)
	}
	if next := h.AuthManager.ResolveExecutionModel(auth, "ks-pool"); next != "ks-pool-a" {
		t.Fatalf("after admission the pool's next model is %q, want ks-pool-a: admission advanced the rotation", next)
	}
}

// Execution resolves the exact suffixed alias, so admission must price its
// model, not the alias without the suffix.
func TestKeySpendResolvesASuffixedAliasAsExecutionDoes(t *testing.T) {
	h, _ := keySpendHandler(t)
	got := h.keySpendBillingModels(cappedContext(), []string{keySpendProvider}, "ks-public(low)")
	if !slices.Contains(got, "ks-low-model") || slices.Contains(got, "ks-base-model") {
		t.Fatalf("billing models %v, want ks-low-model (the suffixed alias's model) and not ks-base-model", got)
	}
}

// The Codex image tool's model is priced only when the request carries the
// tool, and never for a token count.
func TestKeySpendAddsTheImageModelOnlyWithTheImageTool(t *testing.T) {
	h, _ := keySpendHandler(t)
	previous := keyspend.CodexImageToolModel
	keyspend.CodexImageToolModel = func([]byte) string { return "gpt-image-2" } // the executor's selector answers its default without a tool
	t.Cleanup(func() { keyspend.CodexImageToolModel = previous })
	plain := []byte(`{"model":"gpt-x","tools":[{"type":"function","name":"f"}]}`)
	if got := h.keySpendCallModels(cappedContext(), []string{"codex"}, "gpt-x", plain); slices.Contains(got, "gpt-image-2") {
		t.Fatalf("billing models %v for a request without the image tool, want no gpt-image-2", got)
	}
	withTool := []byte(`{"model":"gpt-x","tools":[{"type":"image_generation"}]}`)
	if got := h.keySpendCallModels(cappedContext(), []string{"codex"}, "gpt-x", withTool); !slices.Contains(got, "gpt-image-2") {
		t.Fatalf("billing models %v for a request with the image tool, want gpt-image-2", got)
	}
	// A token count runs no tool: its hook prices the routed models alone.
	if got := h.keySpendBillingModels(cappedContext(), []string{"codex"}, "gpt-x"); slices.Contains(got, "gpt-image-2") {
		t.Fatalf("token-count billing models %v, want no gpt-image-2", got)
	}
}

// An upstream error frame forwarded on a capped key's Responses WebSocket
// carries the key's limit headers, not the account's; other headers stay.
func TestKeySpendWebsocketErrorFrameCarriesTheKeysHeaders(t *testing.T) {
	h, _ := keySpendHandler(t)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil).WithContext(cappedContext())
	for _, frame := range []string{
		`{"type":"error","status":429,"headers":{"X-Codex-Primary-Used-Percent":"97","x-codex-secondary-used-percent":"80","X-Request-Id":"up-1"},"error":{"type":"usage_limit_reached"}}`,
		`{"type":"response.failed","headers":{"X-Codex-Primary-Used-Percent":"97","X-Request-Id":"up-1"},"response":{"id":"r1"}}`,
	} {
		out := h.KeySpendWebsocketPayloads(c, [][]byte{[]byte(frame)})
		if len(out) != 1 {
			t.Fatalf("%s: %d payloads, want 1", frame, len(out))
		}
		headers := ojson.GetBytesNoCopy(out[0], "headers")
		if headers.Get("X-Codex-Primary-Used-Percent").Exists() || headers.Get("x-codex-secondary-used-percent").String() == "80" {
			t.Errorf("the account's limit headers stayed: %s", out[0])
		}
		if headers.Get("X-Request-Id").String() != "up-1" {
			t.Errorf("an unrelated header was dropped: %s", out[0])
		}
		if headers.Get("X-Codex-Secondary-Used-Percent").String() != "0" || headers.Get("X-Codex-Secondary-Window-Minutes").String() != "10080" {
			t.Errorf("the key's weekly headers are missing: %s", out[0])
		}
	}
}
