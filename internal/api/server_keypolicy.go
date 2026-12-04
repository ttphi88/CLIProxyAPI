package api

// Phi's fork: client-key policies (internal/keypolicy). The upstream server
// files call these with one line each.

import (
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const keyPolicyEnforcerContextKey = "keypolicy.enforcer"

// setupKeyPolicy opens the policy file named by CPA_KEY_POLICY_FILE, gives the
// execution handlers its enforcer and makes the enforcer available to the auth
// middlewares of every route. Without the variable it does nothing.
func (s *Server) setupKeyPolicy() {
	store := keypolicy.OpenStoreFromEnv()
	enforcer := keypolicy.NewEnforcer(store)
	if enforcer == nil {
		return
	}
	s.keyPolicyStore = store
	s.handlers.KeyPolicy = enforcer
	s.engine.Use(func(c *gin.Context) {
		c.Set(keyPolicyEnforcerContextKey, enforcer)
		c.Next()
	})
}

// refuseRouteForKeyPolicy runs right after a client key is authenticated. A
// key with a policy may use only the model routes; every authenticated route
// answers 503 while the policy file is broken. It reports whether it aborted.
func refuseRouteForKeyPolicy(c *gin.Context, principal string) bool {
	value, _ := c.Get(keyPolicyEnforcerContextKey)
	enforcer, _ := value.(*keypolicy.Enforcer)
	refusal := enforcer.AdmitRoute(principal, c.FullPath())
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
	}
	if manager := s.handlers.AuthManager; manager != nil {
		api.Accounts = manager.List
	}
	api.RegisterRoutes(group)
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
