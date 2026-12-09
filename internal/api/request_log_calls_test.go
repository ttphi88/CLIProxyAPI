package api

import (
	"context"
	"database/sql"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coresession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type noUsage struct{}

func (noUsage) HandleUsage(context.Context, coreusage.Record) {}

// buildRequestLogger builds the request logger as CPA does, with
// CPA_REQUEST_LOG_DB set to path. Afterwards the recorder is replaced by a
// no-op, so later tests don't write into a removed folder.
func buildRequestLogger(t *testing.T, path string) {
	t.Helper()
	t.Setenv("CPA_REQUEST_LOG_DB", path)
	if _, ok := defaultRequestLoggerFactory(&config.Config{}, filepath.Join(t.TempDir(), "config.yaml")).(*logging.SQLiteRequestLogger); !ok {
		t.Fatal("the factory did not build the SQLite request logger")
	}
	t.Cleanup(func() { coreusage.RegisterNamedPlugin(callRecorderName, noUsage{}) })
}

// callContext is the context of a client request with a Claude Code session
// header, as the handlers build it.
func callContext(requestID string) context.Context {
	ctx := logging.WithRequestID(context.Background(), requestID)
	info, _ := coresession.ExtractSessionInfo(http.Header{
		"X-Claude-Code-Session-Id": {"7c9e6679-7425-40de-944b-e07fc1f90ae7"},
	}, nil, nil)
	return logging.WithClientRequestMetadata(ctx, logging.ClientRequestMetadata{SessionID: info.SessionID})
}

// waitCalls waits up to wait until the calls table has at least n rows with that
// request_id and returns the count.
func waitCalls(t *testing.T, db *sql.DB, requestID string, n int, wait time.Duration) int {
	t.Helper()
	var got int
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err := db.QueryRow("SELECT count(*) FROM calls WHERE request_id = ?", requestID).Scan(&got); err == nil && got >= n {
			return got
		}
	}
	return got
}

func openLog(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestPublishedUsageRecordLeavesOneCallsRow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.sqlite")
	buildRequestLogger(t, path)
	coreusage.PublishRecord(callContext("req-calls-1"), coreusage.Record{
		Provider:        "claude",
		ExecutorType:    "claude",
		Model:           "claude-opus-5-5",
		APIKey:          "client-key-1",
		ParentSessionID: "",
		Stream:          true,
		RequestedAt:     time.Date(2026, 12, 9, 8, 30, 15, 123_456_789, time.FixedZone("plus7", 7*3600)),
		Latency:         2500 * time.Millisecond,
		TTFT:            700 * time.Millisecond,
		Failed:          true,
		Fail:            coreusage.Failure{StatusCode: 529, Body: "overloaded"},
		Detail:          coreusage.Detail{InputTokens: 100, CacheReadTokens: 1000, CacheCreationTokens: 50, OutputTokens: 20},
	})
	db := openLog(t, path)
	if n := waitCalls(t, db, "req-calls-1", 1, 5*time.Second); n != 1 {
		t.Fatalf("%d calls rows for the record, want 1", n)
	}
	var (
		ts, session, key, model, provider               string
		parent                                          sql.NullString
		stream, failed, failStatus                      int
		input, uncached, read, write, output, reasoning int64
		total, latency, ttft                            int64
	)
	err := db.QueryRow(`SELECT ts, session_id, parent_session_id, key_hash, model, provider, stream, input_tokens, uncached_input_tokens,
		cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, total_tokens, latency_ms, ttft_ms, failed, fail_status
		FROM calls WHERE request_id = 'req-calls-1'`).Scan(&ts, &session, &parent, &key, &model, &provider, &stream, &input, &uncached,
		&read, &write, &output, &reasoning, &total, &latency, &ttft, &failed, &failStatus)
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"ts", ts, "2026-12-09T01:30:15.123Z"},
		{"session_id", session, "7c9e6679-7425-40de-944b-e07fc1f90ae7"},
		{"parent_session_id", parent.Valid, false},
		// printf client-key-1 | shasum -a 256
		{"key_hash", key, "64dbdc38ede19b85cac8beccc15d52debb1a30e42c2fa15716ce95ac0913ad09"},
		{"model", model, "claude-opus-5-5"},
		{"provider", provider, "claude"},
		{"stream", stream, 1},
		// Claude reports input without the cache: 100 + 1000 read + 50 written.
		{"input_tokens", input, int64(1150)},
		{"uncached_input_tokens", uncached, int64(100)},
		{"cache_read_tokens", read, int64(1000)},
		{"cache_write_tokens", write, int64(50)},
		{"output_tokens", output, int64(20)},
		{"reasoning_tokens", reasoning, int64(0)},
		{"total_tokens", total, int64(1170)},
		{"latency_ms", latency, int64(2500)},
		{"ttft_ms", ttft, int64(700)},
		{"failed", failed, 1},
		{"fail_status", failStatus, 529},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %#v, want %#v", c.name, c.got, c.want)
		}
	}
}

func TestRequestLoggerBuiltTwiceRecordsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.sqlite")
	buildRequestLogger(t, path)
	buildRequestLogger(t, path)
	coreusage.PublishRecord(callContext("req-calls-twice"), coreusage.Record{Provider: "codex", Model: "gpt-5.5", APIKey: "k"})
	coreusage.PublishRecord(callContext("req-calls-after"), coreusage.Record{Provider: "codex", Model: "gpt-5.5", APIKey: "k"})
	db := openLog(t, path)
	// Records are dispatched in order, and each writer stores its queue in
	// order: once the later record is stored, every writer has had the first.
	if n := waitCalls(t, db, "req-calls-after", 1, 5*time.Second); n < 1 {
		t.Fatal("the later record left no calls row")
	}
	if n := waitCalls(t, db, "req-calls-twice", 2, 300*time.Millisecond); n != 1 {
		t.Fatalf("one record left %d calls rows, want 1", n)
	}
}
