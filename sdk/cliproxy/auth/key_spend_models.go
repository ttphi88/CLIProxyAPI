package auth

// Phi's fork: weekly spend admission prices every model execution may run for
// a call (internal/keypolicy/README.md, "Weekly spend limit").

import (
	"slices"
	"strings"
)

// BillingModels returns every upstream model execution may run for routeModel
// on auth, resolved as executionModelCandidatesWithAlias does but without
// advancing a model pool's rotation: a published route's source model, a Home
// dispatch's model, the whole configured pool, or the resolved alias. A
// thinking suffix stays, as execution keeps it; the price lookup strips it.
func (m *Manager) BillingModels(auth *Auth, routeModel string) []string {
	routeModel = strings.TrimSpace(routeModel)
	if m == nil {
		return []string{routeModel}
	}
	if result, published := m.publishedModelExecutionAliasResult(auth, routeModel); published {
		if result.UpstreamModel == "" {
			return nil
		}
		return []string{result.UpstreamModel}
	}
	routing := m.loadAPIKeyModelRouting()
	requestedModel := RewriteModelForAuth(routeModel, auth)
	aliasResult := m.resolveExecutionAliasResultForRequestedWithRouting(routing, auth, requestedModel)
	upstreamModel := executionAliasPoolModel(auth, requestedModel, aliasResult)
	if auth != nil && auth.Attributes != nil {
		if homeModel := strings.TrimSpace(auth.Attributes[homeUpstreamModelAttributeKey]); homeModel != "" {
			return []string{homeModel}
		}
	}
	if pool := resolveOpenAICompatUpstreamModelPool(routing.config, auth, upstreamModel); len(pool) > 0 {
		return slices.Clone(pool)
	}
	if resolved := m.applyAPIKeyModelAliasWithRouting(routing, auth, upstreamModel); strings.TrimSpace(resolved) != "" {
		return []string{resolved}
	}
	return []string{upstreamModel}
}
