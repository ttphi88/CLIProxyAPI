package openai

// Phi's fork: client-key policy refusals on the Responses WebSocket.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// TestResponsesWebsocketSendsKeyPolicyRefusals: a guest key's refused turn
// arrives as an error event with the refusal's status and code, not as an
// abnormal close or a generic rate_limit_exceeded (review r1, F12).
func TestResponsesWebsocketSendsKeyPolicyRefusals(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const guest, allowed, other = "kp-ws-guest", "kp-ws-allowed", "kp-ws-other"
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&websocketUpstreamDisconnectExecutor{provider: "codex", subscribed: make(chan string, 1)})
	id := "kp-ws-account"
	registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: allowed}, {ID: other}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	reset := time.Now().Add(40 * time.Hour)
	reset5h := time.Now().Add(2 * time.Hour)
	quota := coreauth.QuotaState{ObservedAt: time.Now(), Signals: map[string]string{
		"X-Codex-Primary-Used-Percent":     "85",
		"X-Codex-Primary-Window-Minutes":   "10080",
		"X-Codex-Primary-Reset-At":         strconv.FormatInt(reset.Unix(), 10),
		"X-Codex-Secondary-Used-Percent":   "47",
		"X-Codex-Secondary-Window-Minutes": "300",
		"X-Codex-Secondary-Reset-At":       strconv.FormatInt(reset5h.Unix(), 10),
	}}
	if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive, Quota: quota}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "key-policies.json")
	if err := os.WriteFile(path, []byte(`{"schema":1,"keys":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := keypolicy.OpenStore(path)
	// A weekly spend limit makes the socket capped: its error events get the
	// key's limit headers, except a reserve refusal's, which are the account's.
	policy := keypolicy.Policy{
		Models:      keypolicy.ModelRule{Mode: keypolicy.ModelsAllowlist, Allow: []string{allowed}},
		Reserves:    []keypolicy.Reserve{{Window: keypolicy.WindowWeekly, MinLeftPercent: 20}},
		WeeklyLimit: &keypolicy.WeeklyLimit{USD: 50},
	}
	if _, err := store.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey(guest)}, policy, 0); err != nil {
		t.Fatal(err)
	}
	meter, err := keyspend.Open(filepath.Join(dir, keyspend.File))
	if err != nil {
		t.Fatal(err)
	}
	if err := meter.SetPrices(keyspend.PriceBookDoc{Version: "v1", Models: map[string]keyspend.ModelPrice{allowed: {}}}); err != nil {
		t.Fatal(err)
	}
	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	base.KeyPolicy = keypolicy.NewEnforcer(store, nil).WithMeter(meter)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(coreusage.WithAPIKey(c.Request.Context(), guest))
	})
	router.GET("/v1/responses/ws", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	for model, want := range map[string]struct {
		status int
		code   string
	}{
		other:   {http.StatusForbidden, "model_not_found"},
		allowed: {http.StatusTooManyRequests, "spend_limit_reached"},
	} {
		t.Run(model, func(t *testing.T) {
			conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses/ws", nil)
			if errDial != nil {
				t.Fatalf("dial: %v", errDial)
			}
			defer func() { _ = conn.Close() }()
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+model+`","input":[{"type":"message","role":"user","content":"x"}]}`)); errWrite != nil {
				t.Fatalf("write: %v", errWrite)
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, payload, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Fatalf("read: %v (want an error event with status %d)", errRead, want.status)
			}
			if got := ojson.GetBytesNoCopy(payload, "type").String(); got != "error" {
				t.Fatalf("type = %q: %s", got, payload)
			}
			if got := int(ojson.GetBytesNoCopy(payload, "status").Int()); got != want.status {
				t.Fatalf("status = %d, want %d: %s", got, want.status, payload)
			}
			if got := ojson.GetBytesNoCopy(payload, "error.code").String(); got != want.code {
				t.Fatalf("error.code = %q, want %q: %s", got, want.code, payload)
			}
			if model != allowed {
				return
			}
			// Codex shows the message of usage_limit_reached with code
			// spend_limit_reached, and the account's windows as the limits left.
			if got := ojson.GetBytesNoCopy(payload, "error.type").String(); got != "usage_limit_reached" {
				t.Fatalf("error.type = %q, want usage_limit_reached: %s", got, payload)
			}
			for name, value := range map[string]string{
				"X-Codex-Secondary-Used-Percent":   "85",
				"X-Codex-Secondary-Window-Minutes": "10080",
				"X-Codex-Secondary-Reset-At":       strconv.FormatInt(reset.Unix(), 10),
				"X-Codex-Primary-Used-Percent":     "47",
				"X-Codex-Primary-Window-Minutes":   "300",
				"X-Codex-Primary-Reset-At":         strconv.FormatInt(reset5h.Unix(), 10),
			} {
				if got := ojson.GetBytesNoCopy(payload, "headers."+name).String(); got != value {
					t.Fatalf("headers.%s = %q, want %q: %s", name, got, value, payload)
				}
			}
		})
	}
}
