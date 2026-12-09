package reqlogdb

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// CallTimeLayout is the fixed-width UTC form of calls.ts, so that text order
// is time order.
const CallTimeLayout = "2006-01-02T15:04:05.000Z"

// Call is one upstream model call, built from CPA's usage record. The calls of
// one client request share its RequestID. The calls of a Codex WebSocket
// connection share the connection's RequestID, and each belongs to the WS turn
// row with the latest ts at or before the call's ts.
type Call struct {
	Time            time.Time // when CPA started the upstream call
	RequestID       string    // the same value as requests.request_id
	SessionID       string    // canonical UUID; empty when the client sent none
	ParentSessionID string    // set for subagent sessions
	KeyHash         string    // KeyHash of the client key
	Model           string
	Provider        string
	Stream          bool
	Tokens          CallTokens
	Latency         time.Duration
	TTFT            time.Duration
	Failed          bool
	FailStatus      int // upstream HTTP status of a failed call, 0 otherwise
}

// CallTokens is CPA's normalized token breakdown, the same for every provider:
// Input = UncachedInput + CacheRead + CacheWrite, and Output includes Reasoning.
type CallTokens struct {
	Input         int64
	UncachedInput int64
	CacheRead     int64
	CacheWrite    int64
	Output        int64
	Reasoning     int64
	Total         int64
}

// callsSchema adds the calls table and the indexes that the query API's
// thread, key and request lookups use. The requests(request_id) index is built
// once, on the first start after the upgrade.
const callsSchema = `
CREATE TABLE IF NOT EXISTS calls (
  id                    INTEGER PRIMARY KEY,
  ts                    TEXT NOT NULL,   -- call start, CallTimeLayout (UTC, fixed width)
  request_id            TEXT,            -- requests.request_id
  session_id            TEXT,
  parent_session_id     TEXT,
  key_hash              TEXT,
  model                 TEXT,
  provider              TEXT,
  stream                INTEGER,
  input_tokens          INTEGER,
  uncached_input_tokens INTEGER,
  cache_read_tokens     INTEGER,
  cache_write_tokens    INTEGER,
  output_tokens         INTEGER,
  reasoning_tokens      INTEGER,
  total_tokens          INTEGER,
  latency_ms            INTEGER,
  ttft_ms               INTEGER,         -- NULL when unknown
  failed                INTEGER,
  fail_status           INTEGER          -- NULL for a call that didn't fail
);
CREATE INDEX IF NOT EXISTS calls_ts ON calls(ts);
CREATE INDEX IF NOT EXISTS calls_session ON calls(session_id, ts);
CREATE INDEX IF NOT EXISTS calls_key ON calls(key_hash, ts);
CREATE INDEX IF NOT EXISTS calls_request ON calls(request_id);
CREATE INDEX IF NOT EXISTS requests_request_id ON requests(request_id);
`

// InsertCalls writes calls in one transaction: all of them are stored, or none.
// Empty strings and unknown values are stored as NULL.
func (s *Store) InsertCalls(calls []*Call) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO calls (ts, request_id, session_id, parent_session_id, key_hash, model, provider, stream,
		input_tokens, uncached_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, total_tokens,
		latency_ms, ttft_ms, failed, fail_status) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("insert call: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, c := range calls {
		t := c.Tokens
		_, err = stmt.Exec(c.Time.UTC().Format(CallTimeLayout), text(c.RequestID), text(c.SessionID), text(c.ParentSessionID),
			text(c.KeyHash), text(c.Model), text(c.Provider), c.Stream,
			t.Input, t.UncachedInput, t.CacheRead, t.CacheWrite, t.Output, t.Reasoning, t.Total,
			c.Latency.Milliseconds(), positive(c.TTFT.Milliseconds()), c.Failed, positive(int64(c.FailStatus)))
		if err != nil {
			return fmt.Errorf("insert call: %w", err)
		}
	}
	return tx.Commit()
}

// KeyHash is the sha256 hex of a client key, trimmed: requests.key_hash,
// calls.key_hash and CPAMP's api_key_aliases.api_key_hash. An empty key has
// no hash.
func KeyHash(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func text(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func positive(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: n > 0} }
