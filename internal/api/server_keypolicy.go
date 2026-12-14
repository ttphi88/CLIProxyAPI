package api

// Phi's fork: client-key policies (internal/keypolicy). The upstream server
// files call these with one line each.

import (
	"context"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	codexlive "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/live"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyspend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const keyPolicyEnforcerContextKey = "keypolicy.enforcer"

// keySpendSaveEvery is how often the spend meter writes its snapshot.
const keySpendSaveEvery = 30 * time.Second

// setupKeyPolicy opens the policy file named by CPA_KEY_POLICY_FILE, the
// saved quota readings and the spend meter next to it, gives the execution
// handlers its enforcer and makes the enforcer available to the auth
// middlewares of every route. It hands every usage record to the meter and
// starts the savers that keep the accounts' quota readings and the keys'
// spend across restarts; Stop ends them with a final save. Without the
// variable it does nothing.
func (s *Server) setupKeyPolicy() {
	store := keypolicy.OpenStoreFromEnv()
	if store == nil {
		return
	}
	readings := keypolicy.OpenReadings(store.Path())
	meter, errMeter := keyspend.Open(filepath.Join(filepath.Dir(store.Path()), keyspend.File))
	if errMeter != nil {
		log.WithError(errMeter).Error("key policy: the key usage file can't be opened; keys with a weekly limit get 503 until it can")
	}
	enforcer := keypolicy.NewEnforcer(store, readings).WithMeter(meter)
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	if manager := s.handlers.AuthManager; manager != nil {
		running.Go(func() { readings.Run(ctx, manager.List, time.Minute) })
	}
	detach := func() {}
	if meter != nil {
		detach = coreusage.DefaultManager().SetAccountingSink(meter.HandleUsage)
		running.Go(func() { meter.Run(ctx, keySpendSaveEvery) })
	}
	s.stopKeyPolicyRun = func() { detach(); cancel(); running.Wait() }
	s.keyPolicyStore = store
	s.keyPolicyReadings = readings
	s.handlers.KeyPolicy = enforcer
	s.engine.Use(func(c *gin.Context) {
		c.Set(keyPolicyEnforcerContextKey, enforcer)
		c.Next()
	})
}

// keySpendDrainUntil is when a stop starting now ends the Responses
// WebSockets still running a turn: server.shutdown-timeout later, the budget
// the HTTP requests get.
func (s *Server) keySpendDrainUntil() time.Time {
	budget := 0
	if cfg := s.getConfig(); cfg != nil {
		budget = cfg.ShutdownTimeoutSeconds
	}
	return time.Now().Add(time.Duration(budget) * time.Second)
}

// stopKeyPolicy first ends the Responses WebSockets, idle ones at once and
// the others after their turn or at drainUntil, so the usage of their last
// turns reaches the still attached meter; then it stops the quota readings
// and spend savers after their final saves. It is safe to call more than once.
func (s *Server) stopKeyPolicy(ctx context.Context, drainUntil time.Time) {
	if s.stopKeyPolicyRun != nil {
		if s.handlers != nil {
			s.handlers.Websockets.Drain(ctx, drainUntil)
		}
		s.stopKeyPolicyRun()
	}
}

func enforcerFrom(c *gin.Context) *keypolicy.Enforcer {
	value, _ := c.Get(keyPolicyEnforcerContextKey)
	enforcer, _ := value.(*keypolicy.Enforcer)
	return enforcer
}

// refuseRouteForKeyPolicy runs right after a client key is authenticated. A
// key with a policy may use only the model routes; every authenticated route
// answers 503 while the policy file is broken. It reports whether it aborted.
func refuseRouteForKeyPolicy(c *gin.Context, principal string) bool {
	return abortWithRefusal(c, enforcerFrom(c).AdmitRoute(principal, c.FullPath()))
}

// refuseAnonymousForKeyPolicy runs when authentication found no client key,
// which with an empty key list lets every request through upstream. With key
// policies on, such a request is refused.
func refuseAnonymousForKeyPolicy(c *gin.Context) bool {
	return abortWithRefusal(c, enforcerFrom(c).AdmitAnonymous())
}

// refuseRealtimeSecretForKeyPolicy runs when a realtime client secret
// authenticates. With key policies on, a secret works only while the client
// key that issued it is still a key, so rotating or deleting a key also
// revokes its secrets; then the issuer's route policy applies.
func refuseRealtimeSecretForKeyPolicy(c *gin.Context, manager *sdkaccess.Manager, authorization codexlive.ClientSecretAuthorization) bool {
	if enforcerFrom(c) == nil {
		return false
	}
	if !realtimeIssuerIsCurrent(c.Request.Context(), manager, authorization) {
		closeUnconsumedRequestOnAbort(c)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": gin.H{
			"message": "the API key that issued this realtime client secret is no longer valid",
			"type":    "invalid_request_error",
			"param":   nil,
			"code":    "invalid_realtime_client_secret",
		}})
		return true
	}
	return refuseRouteForKeyPolicy(c, authorization.IssuerPrincipal)
}

// realtimeIssuerIsCurrent asks the access provider that issued the secret
// whether the issuer key still authenticates. A secret without an issuer is
// refused. An issuer from a non-native (plugin) provider can't be checked
// here and keeps working until the secret expires.
func realtimeIssuerIsCurrent(ctx context.Context, manager *sdkaccess.Manager, authorization codexlive.ClientSecretAuthorization) bool {
	issuer := authorization.IssuerPrincipal
	if issuer == "" || manager == nil {
		return false
	}
	if !coreusage.IsNativeAccessProvider(authorization.IssuerProvider) {
		return true
	}
	probe, err := http.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	if err != nil {
		return false
	}
	probe.Header.Set("Authorization", "Bearer "+issuer)
	for _, provider := range manager.Providers() {
		if provider == nil || provider.Identifier() != authorization.IssuerProvider {
			continue
		}
		result, errAuth := provider.Authenticate(ctx, probe)
		return errAuth == nil && result != nil && result.Principal == issuer
	}
	return false
}

// abortWithRefusal writes a key-policy refusal and aborts; it reports whether
// there was one.
func abortWithRefusal(c *gin.Context, refusal *interfaces.ErrorMessage) bool {
	if refusal == nil {
		return false
	}
	closeUnconsumedRequestOnAbort(c)
	for key, values := range refusal.Headers {
		for _, v := range values {
			c.Writer.Header().Add(key, v)
		}
	}
	c.Abort()
	c.Data(refusal.StatusCode, "application/json", refusal.Body)
	return true
}

// registerKeyPolicyRoutes adds /v0/management/key-policies when the feature is on.
func (s *Server) registerKeyPolicyRoutes(group *gin.RouterGroup) {
	if s.keyPolicyStore == nil {
		return
	}
	api := &keypolicy.ManagementAPI{
		Store:    s.keyPolicyStore,
		Keys:     s.mgmt,
		ModelIDs: registryModelIDs,
		Readings: s.keyPolicyReadings,
		Meter:    s.handlers.KeyPolicy.Meter(),
	}
	if manager := s.handlers.AuthManager; manager != nil {
		api.Accounts = manager.List
	}
	api.RegisterRoutes(group)
}

// registerKeySpendRoutes adds the calling key's own usage endpoints in
// Claude's and Codex's shapes when key policies are on. A key without a
// weekly limit gets null windows; a key with one whose spend CPA can't count
// (no meter or no price book) gets the 503 its calls get.
func (s *Server) registerKeySpendRoutes() {
	enforcer := s.handlers.KeyPolicy
	if enforcer == nil {
		return
	}
	usage := func(client keyspend.Client, shape func([]keyspend.Standing) []byte) gin.HandlerFunc {
		return func(c *gin.Context) {
			apiKey := coreusage.APIKeyFromContext(c.Request.Context())
			if enforcer.SpendUnavailable(apiKey) {
				status, body, headers := keyspend.RefusalResponse(client, &keyspend.Refusal{Reason: keyspend.Unavailable})
				for name, values := range headers {
					c.Writer.Header()[name] = values
				}
				c.Data(status, "application/json", body)
				return
			}
			c.Data(http.StatusOK, "application/json", shape(enforcer.SpendStandings(apiKey)))
		}
	}
	auth := AuthMiddleware(s.accessManager)
	s.engine.GET("/api/oauth/usage", auth, usage(keyspend.ClientClaude, keyspend.ClaudeUsage))
	s.engine.GET("/backend-api/wham/usage", auth, usage(keyspend.ClientCodex, keyspend.CodexUsage))
}

func registryModelIDs() []string {
	models := registry.GetGlobalRegistry().GetAvailableModels("openai")
	ids := make([]string, 0, len(models))
	for _, model := range models {
		if id, ok := model["id"].(string); ok && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}
