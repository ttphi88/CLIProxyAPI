package api

// Phi's fork: every usage record becomes a row of the SQLite request log's
// calls table. How it works: cmd/reqlog/README.md ("Calls").

import (
	"context"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// callRecorderName registers the recorder by name, so building the request
// logger again replaces it instead of writing every call twice.
const callRecorderName = "request-log-calls"

// callRecorder writes every usage record as a row of the request log's calls
// table, so the request log holds tokens, timing and sessions itself.
type callRecorder struct{ log *logging.SQLiteRequestLogger }

// HandleUsage converts the record with coreusage.SessionIDs,
// coreusage.EnsureTokenBreakdownForProvider and reqlogdb.KeyHash, then queues it.
func (c callRecorder) HandleUsage(ctx context.Context, record coreusage.Record) {
	session, parent := coreusage.SessionIDs(ctx, record)
	detail := coreusage.EnsureTokenBreakdownForProvider(record.Detail, record.Provider, record.ExecutorType)
	b := detail.TokenBreakdown
	start := record.RequestedAt
	if start.IsZero() {
		start = time.Now()
	}
	call := &reqlogdb.Call{
		Time:            start,
		RequestID:       logging.GetRequestID(ctx),
		SessionID:       session,
		ParentSessionID: parent,
		KeyHash:         reqlogdb.KeyHash(record.APIKey),
		Model:           record.Model,
		Provider:        record.Provider,
		Stream:          record.Stream || coreusage.StreamFromContext(ctx),
		Tokens: reqlogdb.CallTokens{
			Input:         b.Input.TotalTokens,
			UncachedInput: b.Input.UncachedTokens,
			CacheRead:     b.Input.CacheReadTokens,
			CacheWrite:    b.Input.CacheWriteTokens,
			Output:        b.Output.TotalTokens,
			Reasoning:     b.Output.ReasoningTokens,
			Total:         detail.TotalTokens,
		},
		Latency: record.Latency,
		TTFT:    record.TTFT,
		Failed:  record.Failed,
	}
	if record.Failed {
		call.FailStatus = record.Fail.StatusCode
	}
	c.log.LogCall(call)
}

var _ coreusage.Plugin = callRecorder{}
