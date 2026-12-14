package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// Phi's fork: with Codex response steering, follow-up turns skip the execution
// path; a weekly limit set while the socket is open must still stop the next
// turn before the upstream sees it.
func TestDuplexTurnSeesAWeeklyLimitSetWhileTheSocketIsOpen(t *testing.T) {
	var creates atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		for {
			_, raw, errRead := c.ReadMessage()
			if errRead != nil {
				return
			}
			if ojson.GetBytesNoCopy(raw, "type").String() != "response.create" {
				continue
			}
			n := creates.Add(1)
			id := "r" + strings.Repeat("1", int(n))
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"`+id+`"}}`))
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"`+id+`","output":[],"usage":{"input_tokens":1000,"output_tokens":500,"total_tokens":1500}}}`))
		}
	}))
	defer upstream.Close()
	cfg := &config.Config{}
	cfg.Codex.ResponseSteering = true
	cfg.CodexResponseSteering = true
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
	id := "duplex-limit-auth"
	if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"base_url": upstream.URL, "websockets": "true"}, Metadata: map[string]any{"access_token": "t"}}); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: "duplex-limit-model"}})
	defer registry.GetGlobalRegistry().UnregisterClient(id)
	dir := t.TempDir()
	policyPath := filepath.Join(dir, "key-policies.json")
	if err := os.WriteFile(policyPath, []byte(`{"schema":1,"keys":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := keypolicy.OpenStore(policyPath)
	meter, err := keyspend.Open(filepath.Join(dir, keyspend.File))
	if err != nil {
		t.Fatal(err)
	}
	if err := meter.SetPrices(keyspend.PriceBookDoc{Version: "v1", Models: map[string]keyspend.ModelPrice{
		"duplex-limit-model": {Tariff: keyspend.Tariff{Rates: keyspend.Rates{Input: 1, Output: 2}}}}}); err != nil {
		t.Fatal(err)
	}
	meter.HandleUsage(context.Background(), coreusage.Record{APIKey: "key-1", Model: "duplex-limit-model", Provider: "codex", RequestedAt: time.Now(),
		Detail: coreusage.Detail{InputTokens: 1000, OutputTokens: 500, TotalTokens: 1500}})
	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	base.KeyPolicy = keypolicy.NewEnforcer(store, nil).WithMeter(meter)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(coreusage.WithAPIKey(c.Request.Context(), "key-1"))
	})
	router.GET("/v1/responses", h.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	defer downstream.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(8 * time.Second))
	readUntilDone := func(label string) (string, []byte) {
		for {
			_, msg, errRead := c.ReadMessage()
			if errRead != nil {
				t.Fatalf("%s: %v", label, errRead)
			}
			typ := ojson.GetBytesNoCopy(msg, "type").String()
			t.Logf("%s: %s", label, msg)
			if typ == "response.completed" || typ == "error" {
				return typ, msg
			}
		}
	}
	_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"duplex-limit-model","input":[]}`))
	if got, msg := readUntilDone("turn 1 (no policy)"); got != "response.completed" {
		t.Fatalf("turn 1 ended with %s, want response.completed", msg)
	}
	if _, err := store.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey("key-1")},
		keypolicy.Policy{Models: keypolicy.ModelRule{Mode: keypolicy.ModelsAll}, WeeklyLimit: &keypolicy.WeeklyLimit{USD: 0.001}}, 0); err != nil {
		t.Fatal(err)
	}
	_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"duplex-limit-model","input":[]}`))
	got, msg := readUntilDone("turn 2 (over the new limit)")
	if got != "error" || ojson.GetBytesNoCopy(msg, "error.type").String() != "usage_limit_reached" || creates.Load() != 1 {
		t.Fatalf("turn 2 ended with %s and the upstream got %d creates; want a usage_limit_reached error and 1 create", msg, creates.Load())
	}
}
