package main

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
)

// backfillCalls copies CPAMP's usage events from before the first calls row
// into the calls table, in one transaction, mapping CPAMP's normalized token
// columns to CallTokens. A second run finds nothing older than the first row
// and inserts nothing. Run once after the upgrade:
//
//	reqlog <requests.sqlite> backfill-calls <usage.sqlite>
func backfillCalls(ctx context.Context, store *reqlogdb.Store, usagePath string) (inserted int, err error) {
	var first sql.NullString
	if err = store.DB().QueryRowContext(ctx, "SELECT min(ts) FROM calls").Scan(&first); err != nil {
		return 0, err
	}
	before := int64(1) << 62 // no calls yet: every event is older
	if first.Valid {
		t, errParse := time.Parse(time.RFC3339Nano, first.String)
		if errParse != nil {
			return 0, fmt.Errorf("first calls row: ts %q: %w", first.String, errParse)
		}
		before = t.UnixMilli()
	}
	usage, err := sql.Open("sqlite3", "file:"+usagePath+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return 0, err
	}
	defer func() { _ = usage.Close() }()
	rows, err := usage.QueryContext(ctx, `SELECT timestamp_ms, request_id, session_id, parent_session_id, api_key_hash, model, provider, stream,
		coalesce(normalized_total_input_tokens, input_tokens), coalesce(normalized_uncached_input_tokens, input_tokens),
		coalesce(normalized_cache_read_tokens, cache_read_tokens), coalesce(normalized_cache_creation_tokens, cache_creation_tokens),
		output_tokens, reasoning_tokens, total_tokens, latency_ms, ttft_ms, failed, fail_status_code
		FROM usage_events WHERE timestamp_ms < ? ORDER BY timestamp_ms, id`, before)
	if err != nil {
		return 0, fmt.Errorf("read usage events from %s: %w", usagePath, err)
	}
	defer func() { _ = rows.Close() }()
	var calls []*reqlogdb.Call
	for rows.Next() {
		var (
			ms                                     int64
			requestID, session, parent, key        sql.NullString
			model, provider                        sql.NullString
			stream, latency, ttft, failed, failSts sql.NullInt64
			c                                      reqlogdb.Call
		)
		t := &c.Tokens
		if err = rows.Scan(&ms, &requestID, &session, &parent, &key, &model, &provider, &stream, &t.Input, &t.UncachedInput,
			&t.CacheRead, &t.CacheWrite, &t.Output, &t.Reasoning, &t.Total, &latency, &ttft, &failed, &failSts); err != nil {
			return 0, err
		}
		c.Time = time.UnixMilli(ms)
		c.RequestID, c.SessionID, c.ParentSessionID, c.KeyHash = requestID.String, session.String, parent.String, key.String
		c.Model, c.Provider, c.Stream = model.String, provider.String, stream.Int64 != 0
		c.Latency = time.Duration(latency.Int64) * time.Millisecond
		c.TTFT = time.Duration(ttft.Int64) * time.Millisecond
		c.Failed, c.FailStatus = failed.Int64 != 0, int(failSts.Int64)
		calls = append(calls, &c)
	}
	if err = rows.Err(); err != nil {
		return 0, err
	}
	if len(calls) == 0 {
		return 0, nil
	}
	if err = store.InsertCalls(calls); err != nil {
		return 0, err
	}
	return len(calls), nil
}
