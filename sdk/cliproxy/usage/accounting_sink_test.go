package usage

import (
	"context"
	"testing"
)

// The sink sees each record inside Publish, before the plugin queue, with the
// API key Publish fills in from the context; state-only records are skipped.
func TestAccountingSinkRunsInlineBeforeTheQueue(t *testing.T) {
	mgr := NewManager(10)
	t.Cleanup(mgr.Stop)
	var seen []Record
	detach := mgr.SetAccountingSink(func(_ context.Context, record Record) { seen = append(seen, record) })

	ctx := WithAPIKey(context.Background(), "sk-sink")
	mgr.Publish(ctx, Record{Model: "m", Detail: Detail{InputTokens: 3}})
	if len(seen) != 1 || seen[0].APIKey != "sk-sink" || seen[0].Model != "m" {
		t.Fatalf("after Publish returned the sink saw %+v, want the record with the context's key", seen)
	}
	mgr.Publish(ctx, Record{Model: "m", Fail: Failure{StateOnly: true}})
	if len(seen) != 1 {
		t.Fatalf("a state-only record reached the sink: %+v", seen[1:])
	}
	detach()
	mgr.Publish(ctx, Record{Model: "m"})
	if len(seen) != 1 {
		t.Fatal("a detached sink still sees records")
	}
}
