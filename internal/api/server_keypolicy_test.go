package api

// Phi's fork: client-key policy route guard and management routes.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	kpGuestKey  = "kp-guest-key"
	kpOwnerKey  = "kp-owner-key"
	kpMgmtLocal = "kp-local-management"
)

type routeDecision int

const (
	routeAllowed     routeDecision = iota // a key with a policy may use it
	routeRefused                          // client-key route, refused for a key with a policy
	routeNoClientKey                      // not authenticated with client keys at all
)

// keyPolicyRoutes lists every route the server registers outside the
// management API. A route missing here fails TestKeyPolicyRouteCoverage, so a
// rebase that adds a route forces a decision.
var keyPolicyRoutes = map[string]routeDecision{
	"GET /v1/models":                                routeAllowed,
	"GET /v1/models/*model":                         routeAllowed,
	"POST /v1/chat/completions":                     routeAllowed,
	"POST /v1/completions":                          routeAllowed,
	"POST /v1/messages":                             routeAllowed,
	"POST /v1/messages/count_tokens":                routeAllowed,
	"GET /api/oauth/usage":                          routeAllowed,
	"GET /backend-api/wham/usage":                   routeAllowed,
	"GET /v1/responses":                             routeAllowed, // Responses WebSocket: every turn runs the execution handlers
	"POST /v1/responses":                            routeAllowed,
	"POST /v1/responses/compact":                    routeAllowed, // ExecuteWithAuthManager
	"POST /v1/decisions":                            routeAllowed, // ExecuteWithAuthManager with the decisions protocol
	"GET /backend-api/codex/responses":              routeAllowed,
	"POST /backend-api/codex/responses":             routeAllowed,
	"POST /backend-api/codex/responses/compact":     routeAllowed,
	"GET /v1beta/models":                            routeAllowed,
	"GET /v1beta/models/*action":                    routeAllowed,
	"POST /v1beta/models/*action":                   routeAllowed,
	"POST /v1/images/generations":                   routeRefused,
	"POST /v1/images/edits":                         routeRefused,
	"POST /v1/files":                                routeRefused, // Codex video upload, like the video routes
	"DELETE /v1/files/:file_id":                     routeRefused,
	"POST /v1/videos":                               routeRefused,
	"POST /v1/videos/generations":                   routeRefused,
	"POST /v1/videos/edits":                         routeRefused,
	"POST /v1/videos/extensions":                    routeRefused,
	"GET /v1/videos/:request_id":                    routeRefused,
	"POST /v1/audio/speech":                         routeRefused,
	"POST /v1/tts":                                  routeRefused,
	"POST /v1/alpha/search":                         routeRefused,
	"POST /v1/live":                                 routeRefused,
	"GET /v1/live/:call_id":                         routeRefused,
	"GET /v1/realtime":                              routeRefused,
	"POST /v1/realtime":                             routeRefused,
	"POST /v1/realtime/calls":                       routeRefused,
	"GET /v1/realtime/calls/:call_id":               routeRefused,
	"POST /v1/realtime/client_secrets":              routeRefused,
	"POST /v1/realtime/sessions":                    routeRefused,
	"POST /v1/realtime/transcription_sessions":      routeRefused,
	"GET /v1/realtime/translations":                 routeRefused,
	"POST /v1/realtime/translations":                routeRefused,
	"POST /v1/realtime/translations/client_secrets": routeRefused,
	"POST /v1/realtime/calls/:call_id/hangup":       routeRefused,
	"POST /v1/realtime/calls/:call_id/accept":       routeRefused,
	"POST /v1/realtime/calls/:call_id/reject":       routeRefused,
	"POST /v1/realtime/calls/:call_id/refer":        routeRefused,
	"POST /openai/v1/videos":                        routeRefused,
	"GET /openai/v1/videos/:video_id/content":       routeRefused,
	"GET /openai/v1/videos/:video_id":               routeRefused,
	"POST /backend-api/codex/alpha/search":          routeRefused,
	"GET /muse-code/models":                         routeRefused,
	"GET /muse-code/config":                         routeRefused,
	"POST /muse-code/search":                        routeRefused,
	"POST /muse-code/browser_open":                  routeRefused,
	"POST /v1beta/interactions":                     routeRefused,
	"GET /":                                         routeNoClientKey,
	"GET /healthz":                                  routeNoClientKey,
	"HEAD /healthz":                                 routeNoClientKey,
	"GET /management.html":                          routeNoClientKey,
	"GET /anthropic/callback":                       routeNoClientKey,
	"GET /codex/callback":                           routeNoClientKey,
	"GET /antigravity/callback":                     routeNoClientKey,
	"GET /callback":                                 routeNoClientKey,
	"GET /devin/callback":                           routeNoClientKey,
	"GET /google-ultra/callback":                    routeNoClientKey,
	// The tunnel checks the key list itself and uses no upstream account
	// (an open risk in internal/keypolicy/README.md).
	"GET /v1/tunnel":     routeNoClientKey,
	"POST /v1/tunnel":    routeNoClientKey,
	"PUT /v1/tunnel":     routeNoClientKey,
	"PATCH /v1/tunnel":   routeNoClientKey,
	"DELETE /v1/tunnel":  routeNoClientKey,
	"HEAD /v1/tunnel":    routeNoClientKey,
	"TRACE /v1/tunnel":   routeNoClientKey,
	"CONNECT /v1/tunnel": routeNoClientKey,
}

// managementRoute reports routes behind the management secret, not client keys.
func managementRoute(path string) bool {
	return strings.HasPrefix(path, "/v0/management/") || strings.HasPrefix(path, "/v8/management/")
}

// unlistedRoutes returns the registered routes keyPolicyRoutes does not decide.
func unlistedRoutes(routes gin.RoutesInfo) []string {
	var missing []string
	for _, route := range routes {
		key := route.Method + " " + route.Path
		if _, listed := keyPolicyRoutes[key]; !listed && !managementRoute(route.Path) {
			missing = append(missing, key)
		}
	}
	slices.Sort(missing)
	return missing
}

// newKeyPolicyServer starts a server with CPA_KEY_POLICY_FILE set to a file
// holding content; kpGuestKey gets a gpt-kp-visible-only policy unless the
// content is empty (a missing file).
func newKeyPolicyServer(t *testing.T, content string) (*Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key-policies.json")
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(keypolicy.EnvFile, path)
	t.Setenv("MANAGEMENT_PASSWORD", "")
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{kpGuestKey, kpOwnerKey}}}
	cfg.RemoteManagement.SecretKey = "kp-configured-secret"
	s := newTestServerWithConfig(t, cfg, WithLocalManagementPassword(kpMgmtLocal))
	if content != "" {
		policy := keypolicy.Policy{Models: keypolicy.ModelRule{Mode: keypolicy.ModelsAllowlist, Allow: []string{"gpt-kp-visible", "gemini-kp-visible"}}}
		if _, err := s.keyPolicyStore.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey(kpGuestKey)}, policy, 0); err != nil {
			t.Fatal(err)
		}
	}
	return s, path
}

func serve(s *Server, method, path, bearer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.RemoteAddr = "127.0.0.1:9000"
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	return rec
}

func manage(s *Server, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.RemoteAddr = "127.0.0.1:9000"
	req.Header.Set("X-Management-Key", kpMgmtLocal)
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	return rec
}

func errorCode(rec *httptest.ResponseRecorder) string {
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Error.Code
}

// concretePath fills route parameters so the request matches the route.
func concretePath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, ":") || strings.HasPrefix(part, "*") {
			parts[i] = "kp-param"
		}
	}
	return strings.Join(parts, "/")
}

func TestKeyPolicyRouteCoverage(t *testing.T) {
	s, _ := newKeyPolicyServer(t, `{"schema":1,"keys":{}}`)

	t.Run("every registered route is decided", func(t *testing.T) {
		if missing := unlistedRoutes(s.engine.Routes()); len(missing) > 0 {
			t.Fatalf("routes in neither the allowed nor the refused list: %v\nDecide each in keyPolicyRoutes and, for allowed ones, in keypolicy's modelRoutes.", missing)
		}
		registered := map[string]bool{}
		for _, route := range s.engine.Routes() {
			registered[route.Method+" "+route.Path] = true
		}
		for key := range keyPolicyRoutes {
			if !registered[key] {
				t.Errorf("listed route %s is not registered; remove it", key)
			}
		}
	})

	t.Run("an unlisted route fails the check", func(t *testing.T) {
		extra, _ := newKeyPolicyServer(t, `{"schema":1,"keys":{}}`)
		extra.engine.POST("/v1/brand-new-upstream-route", func(c *gin.Context) {})
		if missing := unlistedRoutes(extra.engine.Routes()); !slices.Equal(missing, []string{"POST /v1/brand-new-upstream-route"}) {
			t.Fatalf("unlisted = %v, want the new route reported", missing)
		}
	})

	t.Run("the guard follows the list", func(t *testing.T) {
		for key, decision := range keyPolicyRoutes {
			if decision == routeNoClientKey {
				continue
			}
			method, path, _ := strings.Cut(key, " ")
			rec := serve(s, method, concretePath(path), kpGuestKey, "{}")
			refused := rec.Code == http.StatusForbidden && errorCode(rec) == "route_not_allowed"
			if refused != (decision == routeRefused) {
				t.Errorf("%s with a policy key: %d %s; want refused=%v", key, rec.Code, errorCode(rec), decision == routeRefused)
			}
			if decision == routeRefused {
				if rec := serve(s, method, concretePath(path), kpOwnerKey, "{}"); errorCode(rec) == "route_not_allowed" {
					t.Errorf("%s refused a key without a policy", key)
				}
			}
		}
	})

	t.Run("management is not reachable with a client key", func(t *testing.T) {
		if rec := serve(s, http.MethodGet, "/v0/management/key-policies", kpGuestKey, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("client key on management = %d, want 401", rec.Code)
		}
	})
}

func TestKeyPolicyRealtimeClientSecretIsGuarded(t *testing.T) {
	s, _ := newKeyPolicyServer(t, `{"schema":1,"keys":{}}`)
	// The owner has no policy yet, so it may mint a realtime client secret.
	rec := serve(s, http.MethodPost, "/v1/realtime/client_secrets", kpOwnerKey, `{"session":{"type":"realtime","model":"gpt-realtime"}}`)
	var created struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Value == "" {
		t.Fatalf("client secret = %d %s", rec.Code, rec.Body.String())
	}
	// The issuing key gets a policy; the secret must not keep the realtime route open.
	policy := keypolicy.Policy{Models: keypolicy.ModelRule{Mode: keypolicy.ModelsAll}}
	if _, err := s.keyPolicyStore.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey(kpOwnerKey)}, policy, 0); err != nil {
		t.Fatal(err)
	}
	rec = serve(s, http.MethodPost, "/v1/realtime/calls", created.Value, "{}")
	if rec.Code != http.StatusForbidden || errorCode(rec) != "route_not_allowed" {
		t.Fatalf("client secret of a key with a policy = %d %s, want 403 route_not_allowed", rec.Code, rec.Body.String())
	}
}

func TestKeyPolicyBrokenStoreRefusesKeysButKeepsManagement(t *testing.T) {
	s, path := newKeyPolicyServer(t, "")
	for _, key := range []string{kpGuestKey, kpOwnerKey} {
		if rec := serve(s, http.MethodGet, "/v1/models", key, ""); rec.Code != http.StatusServiceUnavailable || errorCode(rec) != "key_policy_unavailable" {
			t.Fatalf("broken store, %s: %d %s, want 503 key_policy_unavailable", key, rec.Code, rec.Body.String())
		}
	}
	rec := manage(s, http.MethodGet, "/v0/management/key-policies", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"broken"`) {
		t.Fatalf("management on a broken store = %d %s", rec.Code, rec.Body.String())
	}
	if rec := manage(s, http.MethodPut, "/v0/management/key-policies", `{"schema":1,"keys":{}}`); rec.Code != http.StatusOK {
		t.Fatalf("repair = %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(s, http.MethodGet, "/v1/models", kpOwnerKey, ""); rec.Code != http.StatusOK {
		t.Fatalf("after repair = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("repair did not write the file: %v", err)
	}
}

func TestKeyPolicyOffWithoutTheEnvironmentVariable(t *testing.T) {
	t.Setenv(keypolicy.EnvFile, "")
	t.Setenv("MANAGEMENT_PASSWORD", "")
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{kpOwnerKey}}}
	cfg.RemoteManagement.SecretKey = "kp-configured-secret"
	s := newTestServerWithConfig(t, cfg, WithLocalManagementPassword(kpMgmtLocal))
	if rec := manage(s, http.MethodGet, "/v0/management/key-policies", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("key-policies without %s = %d, want 404", keypolicy.EnvFile, rec.Code)
	}
	if rec := manage(s, http.MethodGet, "/v0/management/api-keys", ""); rec.Code != http.StatusOK {
		t.Fatalf("management api-keys = %d, want 200 (management is up)", rec.Code)
	}
	if rec := serve(s, http.MethodPost, "/v1/images/generations", kpOwnerKey, "{}"); errorCode(rec) == "route_not_allowed" {
		t.Fatal("route guard active without the environment variable")
	}
}

func TestKeyPolicyHidesGeminiModelDetails(t *testing.T) {
	s, _ := newKeyPolicyServer(t, `{"schema":1,"keys":{}}`)
	const client = "kp-gemini-client"
	registry.GetGlobalRegistry().RegisterClient(client, "gemini", []*registry.ModelInfo{
		{ID: "gemini-kp-visible", Name: "models/gemini-kp-visible"},
		{ID: "gemini-kp-hidden", Name: "models/gemini-kp-hidden"},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(client) })
	if rec := serve(s, http.MethodGet, "/v1beta/models/gemini-kp-hidden", kpGuestKey, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("hidden model detail for the guest = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if rec := serve(s, http.MethodGet, "/v1beta/models/gemini-kp-visible", kpGuestKey, ""); rec.Code != http.StatusOK {
		t.Fatalf("allowed model detail for the guest = %d, want 200", rec.Code)
	}
	if rec := serve(s, http.MethodGet, "/v1beta/models/gemini-kp-hidden", kpOwnerKey, ""); rec.Code != http.StatusOK {
		t.Fatalf("model detail for a key without a policy = %d, want 200", rec.Code)
	}
	rec := serve(s, http.MethodGet, "/v1beta/models", kpGuestKey, "")
	if !strings.Contains(rec.Body.String(), "gemini-kp-visible") || strings.Contains(rec.Body.String(), "gemini-kp-hidden") {
		t.Fatalf("guest Gemini list = %s, want only the allowed model", rec.Body.String())
	}
}

// reloadKeys applies a config whose client keys are keys, as a config reload does.
func reloadKeys(s *Server, keys ...string) {
	s.cfgMu.RLock()
	next := s.cfg.CloneForRuntime()
	s.cfgMu.RUnlock()
	next.APIKeys = keys
	s.UpdateClients(next)
}

// TestKeyPolicyRefusesRequestsWhenNoClientKeyIsLeft: with an empty key list
// CPA authenticates nobody and, upstream, lets every request through; with
// key policies on that must fail closed (review r1, F4).
func TestKeyPolicyRefusesRequestsWhenNoClientKeyIsLeft(t *testing.T) {
	s, _ := newKeyPolicyServer(t, `{"schema":1,"keys":{}}`)
	if rec := serve(s, http.MethodGet, "/v1/models", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no credentials with keys configured = %d, want 401", rec.Code)
	}
	reloadKeys(s)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/v1/models"},
		{http.MethodPost, "/v1/chat/completions"},
		{http.MethodPost, "/v1/responses"},
		{http.MethodPost, "/v1/images/generations"},
		{http.MethodGet, "/v1beta/models"},
	} {
		if rec := serve(s, route.method, route.path, "", `{"model":"gpt-kp-visible"}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with no client key left = %d %s, want 401", route.method, route.path, rec.Code, rec.Body.String())
		}
	}
	if rec := manage(s, http.MethodGet, "/v0/management/key-policies", ""); rec.Code != http.StatusOK {
		t.Fatalf("management with no client key left = %d, want 200", rec.Code)
	}
	reloadKeys(s, kpOwnerKey)
	if rec := serve(s, http.MethodGet, "/v1/models", kpOwnerKey, ""); rec.Code != http.StatusOK {
		t.Fatalf("after a key is added back = %d, want 200", rec.Code)
	}

	// Without CPA_KEY_POLICY_FILE upstream behaviour stays: no keys, no auth.
	t.Setenv(keypolicy.EnvFile, "")
	off := newTestServerWithConfig(t, &proxyconfig.Config{})
	if rec := serve(off, http.MethodGet, "/v1/models", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("no keys and no key policies = %d, want 200 as upstream", rec.Code)
	}
}

// TestKeyPolicyRealtimeSecretNeedsALiveIssuer: a client secret minted before
// its key got a policy must not work again once rotation or deletion removed
// the key and its policy (review r1, F11).
func TestKeyPolicyRealtimeSecretNeedsALiveIssuer(t *testing.T) {
	s, _ := newKeyPolicyServer(t, `{"schema":1,"keys":{}}`)
	rec := serve(s, http.MethodPost, "/v1/realtime/client_secrets", kpOwnerKey, `{"session":{"type":"realtime","model":"gpt-realtime"}}`)
	var created struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Value == "" {
		t.Fatalf("client secret = %d %s", rec.Code, rec.Body.String())
	}
	entry, err := s.keyPolicyStore.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey(kpOwnerKey)}, keypolicy.Policy{Models: keypolicy.ModelRule{Mode: keypolicy.ModelsAll}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rec := serve(s, http.MethodPost, "/v1/realtime/calls", created.Value, "{}"); rec.Code != http.StatusForbidden {
		t.Fatalf("secret of a key with a policy = %d, want 403", rec.Code)
	}
	// The key is rotated away: it leaves the key list and its policy is dropped.
	reloadKeys(s, kpGuestKey, "kp-rotated-owner")
	if err := s.keyPolicyStore.Delete(keypolicy.PolicyID{Hash: keypolicy.HashKey(kpOwnerKey)}, entry.Revision); err != nil {
		t.Fatal(err)
	}
	if rec := serve(s, http.MethodPost, "/v1/realtime/calls", created.Value, "{}"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("secret whose issuer is no longer a key = %d %s, want 401", rec.Code, rec.Body.String())
	}
}

// TestKeyPolicyStopSavesQuotaReadings: Stop ends the readings saver with a
// final save, so a restart finds the accounts' last quota readings.
func TestKeyPolicyStopSavesQuotaReadings(t *testing.T) {
	s, path := newKeyPolicyServer(t, `{"schema":1,"keys":{}}`)
	observed := time.Now().Add(-time.Minute).UTC()
	account := &coreauth.Auth{ID: "claude-kp", Provider: "claude", Quota: coreauth.QuotaState{
		ObservedAt: observed, Signals: map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "0.85"},
	}}
	if _, err := s.handlers.AuthManager.Register(context.Background(), account); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	restarted := keypolicy.OpenReadings(path)
	if quota := restarted.Quota(&coreauth.Auth{ID: account.ID, Provider: "claude"}); !quota.ObservedAt.Equal(observed) {
		t.Fatalf("after Stop: saved quota = %+v, want the reading observed at %s", quota, observed)
	}
}
