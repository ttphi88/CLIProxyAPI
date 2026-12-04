package auth

// Phi's fork: per-request account gate for client-key policies
// (internal/keypolicy). authSelectionEligibility.allows consults the gate on
// every pick path, so a key with a reserve never lands on an account the gate
// refuses, including pinned, session-affinity and retry picks.

import (
	"context"
	"slices"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// AccountGate decides whether a request may use an account. It is an
// interface because sdk/cliproxy/auth must not import internal/keypolicy,
// whose Gate implements it.
type AccountGate interface {
	AllowAccount(auth *Auth) bool // runs under selection locks: no I/O, no blocking, no state
}

type accountGateContextKey struct{}

// WithAccountGate attaches a gate to the request context.
func WithAccountGate(ctx context.Context, gate AccountGate) context.Context {
	return context.WithValue(ctx, accountGateContextKey{}, gate)
}

func accountGateFromContext(ctx context.Context) AccountGate {
	if ctx == nil {
		return nil
	}
	gate, _ := ctx.Value(accountGateContextKey{}).(AccountGate)
	return gate
}

// AccountsForModel returns clones of the enabled accounts of providers that
// serve model, the set a pick for this request scans. Used only on refusal.
func (m *Manager) AccountsForModel(providers []string, model string) []*Auth {
	if m == nil {
		return nil
	}
	targets := make([]string, 0, len(providers))
	for _, provider := range m.normalizeProviders(providers) {
		targets = append(targets, canonicalSchedulingProvider(provider))
	}
	reg := registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*Auth
	for _, auth := range m.auths {
		if isAuthDisabled(auth) || !slices.Contains(targets, canonicalSchedulingProvider(executorKeyFromAuth(auth))) {
			continue
		}
		if !m.authSupportsRouteModel(reg, auth, model) {
			continue
		}
		out = append(out, auth.Clone())
	}
	return out
}

// ServesDecisions reports whether the account serves model on /v1/decisions,
// the check the decisions selector makes before it reports model_not_found.
func (a *Auth) ServesDecisions(model string) bool {
	return a != nil && a.allowsModelProtocol(model, true)
}
