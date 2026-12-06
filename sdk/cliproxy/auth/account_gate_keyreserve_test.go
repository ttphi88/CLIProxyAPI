package auth_test

// Phi's fork: the client-key reserve gate on real pick paths.

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// idExecutor answers every request with the ID of the account it ran on.
type idExecutor struct{}

func (idExecutor) Identifier() string { return "codex" }
func (idExecutor) Execute(_ context.Context, auth *coreauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}
func (e idExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	resp, _ := e.Execute(ctx, auth, req, opts)
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: resp.Payload}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}
func (idExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}
func (e idExecutor) CountTokens(ctx context.Context, auth *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.Execute(ctx, auth, req, opts)
}
func (idExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// weeklyQuota is a Codex quota snapshot with leftPercent of the week left.
func weeklyQuota(leftPercent int, reset time.Time) coreauth.QuotaState {
	return coreauth.QuotaState{ObservedAt: time.Now(), Signals: map[string]string{
		"X-Codex-Primary-Used-Percent":   strconv.Itoa(100 - leftPercent),
		"X-Codex-Primary-Window-Minutes": "10080",
		"X-Codex-Primary-Reset-At":       strconv.FormatInt(reset.Unix(), 10),
	}}
}

// gateFor stores a policy with a weekly reserve for key and admits a request.
func gateFor(t *testing.T, manager *coreauth.Manager, key string, reservePercent int, model string) *keypolicy.Gate {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key-policies.json")
	if err := os.WriteFile(path, []byte(`{"schema":1,"keys":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := keypolicy.OpenStore(path)
	policy := keypolicy.Policy{
		Models:   keypolicy.ModelRule{Mode: keypolicy.ModelsAll},
		Reserves: []keypolicy.Reserve{{Window: keypolicy.WindowWeekly, MinLeftPercent: reservePercent}},
	}
	if _, err := store.Put(keypolicy.PolicyID{Hash: keypolicy.HashKey(key)}, policy, 0); err != nil {
		t.Fatal(err)
	}
	gate, refusal := keypolicy.NewEnforcer(store, nil).Admit(key, model, nil, manager.AccountsForModel)
	if refusal != nil || gate == nil {
		t.Fatalf("Admit = %v, %+v; want a gate", gate, refusal)
	}
	return gate
}

func registerAccount(t *testing.T, manager *coreauth.Manager, id string, quota coreauth.QuotaState, models ...string) {
	t.Helper()
	infos := make([]*registry.ModelInfo, 0, len(models))
	for _, model := range models {
		infos = append(infos, &registry.ModelInfo{ID: model})
	}
	registry.GetGlobalRegistry().RegisterClient(id, "codex", infos)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive, Quota: quota}); err != nil {
		t.Fatal(err)
	}
}

// TestKeyReserveSessionAffinity: a guest session leaves an account at the
// reserve, while another key's session on that account keeps its pin.
func TestKeyReserveSessionAffinity(t *testing.T) {
	for name, newFallback := range map[string]func() coreauth.Selector{
		"round-robin":          func() coreauth.Selector { return &coreauth.RoundRobinSelector{} },
		"weighted-round-robin": func() coreauth.Selector { return &coreauth.WeightedRoundRobinSelector{} },
	} {
		for _, stream := range []bool{false, true} {
			t.Run(name+"/stream="+strconv.FormatBool(stream), func(t *testing.T) {
				const model = "keyreserve-affinity-model"
				selector := coreauth.NewSessionAffinitySelector(newFallback())
				t.Cleanup(selector.Stop)
				manager := coreauth.NewManager(nil, selector, nil)
				manager.SetRetryConfig(0, 0, 0)
				manager.RegisterExecutor(idExecutor{})
				reset := time.Now().Add(48 * time.Hour)
				low, high := "keyreserve-low-"+t.Name(), "keyreserve-high-"+t.Name()

				pick := func(ctx context.Context, session string) (string, error) {
					opts := cliproxyexecutor.Options{Stream: stream, Headers: http.Header{"X-Session-Id": []string{session}}, Metadata: map[string]any{}}
					req := cliproxyexecutor.Request{Model: model}
					if !stream {
						resp, err := manager.Execute(ctx, []string{"codex"}, req, opts)
						return string(resp.Payload), err
					}
					result, err := manager.ExecuteStream(ctx, []string{"codex"}, req, opts)
					if err != nil {
						return "", err
					}
					var out []byte
					for chunk := range result.Chunks {
						out = append(out, chunk.Payload...)
					}
					return string(out), nil
				}
				expect := func(label string, ctx context.Context, session, want string) {
					t.Helper()
					got, err := pick(ctx, session)
					if err != nil || got != want {
						t.Fatalf("%s: picked %q (error %v), want %s", label, got, err, want)
					}
				}

				// Only the low account exists: three sessions bind to it.
				registerAccount(t, manager, low, weeklyQuota(15, reset), model)
				bg := context.Background()
				expect("guest session binds", bg, "guest-session", low)
				expect("second guest session binds", bg, "guest-session-2", low)
				expect("owner session binds", bg, "owner-session", low)
				registerAccount(t, manager, high, weeklyQuota(60, reset), model)

				guest20 := coreauth.WithAccountGate(bg, gateFor(t, manager, "guest", 20, model))
				guest10 := coreauth.WithAccountGate(bg, gateFor(t, manager, "guest-2", 10, model))
				expect("20% reserve moves the guest off the 15% account", guest20, "guest-session", high)
				expect("the guest stays off it on the next turn", guest20, "guest-session", high)
				expect("another key's session keeps its pin", bg, "owner-session", low)
				expect("a 10% reserve keeps its session on the 15% account", guest10, "guest-session-2", low)

				guest80 := coreauth.WithAccountGate(bg, gateFor(t, manager, "guest-3", 80, model))
				if got, err := pick(guest80, "guest-session-3"); err == nil {
					t.Fatalf("80%% reserve picked %s; want no account (15%% and 60%% left)", got)
				}
				expect("the owner still gets the low account afterwards", bg, "owner-session", low)
			})
		}
	}
}

// TestKeyReserveRefusalUsesAccountsServingTheModel: when the reserve leaves no
// account, Retry-After comes from the accounts that serve the requested model,
// not from an account of the same provider that serves another model.
func TestKeyReserveRefusalUsesAccountsServingTheModel(t *testing.T) {
	const model, otherModel = "keyreserve-refusal-model", "keyreserve-other-model"
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(idExecutor{})
	serving := time.Now().Add(30 * time.Hour).Truncate(time.Second)
	other := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	registerAccount(t, manager, "keyreserve-serving", weeklyQuota(10, serving), model)
	registerAccount(t, manager, "keyreserve-other", weeklyQuota(5, other), otherModel)

	gate := gateFor(t, manager, "guest", 20, model)
	ctx := coreauth.WithAccountGate(context.Background(), gate)
	opts := cliproxyexecutor.Options{Metadata: map[string]any{}}
	_, err := manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: model}, opts)
	if err == nil {
		t.Fatal("the only account serving the model is below the reserve; want an error")
	}
	refusal := gate.Refusal(err, opts.SourceFormat, []string{"codex"}, model)
	if refusal == nil || refusal.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("Refusal(%v) = %+v, want 429", err, refusal)
	}
	retryAfter, _ := strconv.ParseInt(refusal.Headers.Get("Retry-After"), 10, 64)
	want := time.Until(serving).Seconds()
	if float64(retryAfter) < want-5 || float64(retryAfter) > want+5 {
		t.Fatalf("Retry-After = %d s, want about %.0f s (the serving account's reset, not the other model's account at 2 h)", retryAfter, want)
	}
	if got := len(manager.AccountsForModel([]string{"codex"}, model)); got != 1 {
		t.Fatalf("AccountsForModel = %d accounts, want 1", got)
	}
}

// TestKeyReserveDecisionsRefusalCountsDecisionsAccountsOnly: on a decisions
// request the refusal counts only accounts that serve the model on
// /v1/decisions, whatever the selector's error (review r1 F6, r2 F16). An
// account below the reserve that serves the model elsewhere keeps the
// selector's exact 404 model_not_found when no account serves it on
// decisions, and its auth_unavailable when the decisions account is down.
func TestKeyReserveDecisionsRefusalCountsDecisionsAccountsOnly(t *testing.T) {
	const model = "keyreserve-decisions-model"
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(idExecutor{})
	registerAccount(t, manager, "keyreserve-no-decisions", weeklyQuota(5, time.Now().Add(30*time.Hour)), model)

	gate := gateFor(t, manager, "guest", 20, model)
	ctx := coreauth.WithAccountGate(context.Background(), gate)
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIDecisions, Metadata: map[string]any{}}
	_, err := manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: model}, opts)
	var authErr *coreauth.Error
	if !errors.As(err, &authErr) || authErr.Code != "model_not_found" || authErr.HTTPStatus != http.StatusNotFound {
		t.Fatalf("Execute = %v, want the decisions selector's 404 model_not_found", err)
	}
	if refusal := gate.Refusal(err, opts.SourceFormat, []string{"codex"}, model); refusal != nil {
		t.Fatalf("Refusal(%v) = %d %s; the model has no decisions account, so the 404 must stand", err, refusal.StatusCode, refusal.Body)
	}

	// A decisions account that is down: the selector says auth_unavailable,
	// and the account below the reserve still doesn't count.
	const down = "keyreserve-decisions-down"
	registry.GetGlobalRegistry().RegisterClient(down, "codex", []*registry.ModelInfo{{ID: model, SupportsDecisions: true}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(down) })
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{ID: down, Provider: "codex", Status: coreauth.StatusError, Unavailable: true,
		LastError: &coreauth.Error{Code: "unauthorized", Message: "token revoked", HTTPStatus: http.StatusUnauthorized}}); errRegister != nil {
		t.Fatal(errRegister)
	}
	_, err = manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: model}, opts)
	if !errors.As(err, &authErr) || (authErr.Code != "auth_unavailable" && authErr.Code != "auth_not_found") {
		t.Fatalf("Execute = %v, want the selector's no-account error", err)
	}
	if refusal := gate.Refusal(err, opts.SourceFormat, []string{"codex"}, model); refusal != nil {
		t.Fatalf("Refusal(%v) = %d %s; no decisions account is below the reserve, so CPA's error must stand", err, refusal.StatusCode, refusal.Body)
	}
	// The same error on a non-decisions request counts the account below the reserve.
	if refusal := gate.Refusal(err, sdktranslator.FormatOpenAI, []string{"codex"}, model); refusal == nil || refusal.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("Refusal on a chat request = %+v, want 429: the account below the reserve serves chat", refusal)
	}
}
