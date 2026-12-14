package auth

import (
	"context"
	"slices"
	"testing"
)

// BillingModels must name the same models as execution's candidates, in any
// order, for every shape of resolution; if upstream changes the resolution,
// this test shows the copy drifted.
func TestBillingModelsMatchExecutionCandidates(t *testing.T) {
	m := newMultiModelPoolTestManager()
	ctx := WithSkipPersist(context.Background())
	auth, err := m.Register(ctx, newCompatTestAuth("ks-billing", "CompatA"))
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"shared-alias", "second-alias", "upstream-b1", "shared-alias(high)", "unknown-model"} {
		billed := m.BillingModels(auth, model)
		executed, _, _, _ := m.executionModelCandidatesWithAlias(auth, model)
		sortedBilled, sortedExecuted := slices.Sorted(slices.Values(billed)), slices.Sorted(slices.Values(executed))
		if !slices.Equal(sortedBilled, sortedExecuted) {
			t.Errorf("%s: billing models %v, execution candidates %v", model, billed, executed)
		}
	}
}
