package reqlogdb

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestInsertCallsStoresFixedWidthUTCAndNulls(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "log.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	plus7 := time.FixedZone("plus7", 7*3600)
	calls := []*Call{
		{Time: time.Date(2026, 12, 9, 8, 0, 5, 0, plus7), RequestID: "req-1", SessionID: "s-1", ParentSessionID: "p-1",
			KeyHash: KeyHash("k"), Model: "m", Provider: "claude", Stream: true,
			Tokens:  CallTokens{Input: 1150, UncachedInput: 100, CacheRead: 1000, CacheWrite: 50, Output: 20, Reasoning: 5, Total: 1170},
			Latency: 1500 * time.Millisecond, TTFT: 300 * time.Millisecond, Failed: true, FailStatus: 429},
		{Time: time.Date(2026, 12, 9, 1, 0, 5, 120_000_000, time.UTC), Model: "m2"},
	}
	if err = s.InsertCalls(calls); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB().Query(`SELECT ts, request_id, session_id, parent_session_id, key_hash, provider, stream, input_tokens,
		uncached_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, total_tokens,
		latency_ms, ttft_ms, failed, fail_status FROM calls ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got [][]any
	for rows.Next() {
		v := make([]any, 18)
		p := make([]any, len(v))
		for i := range v {
			p[i] = &v[i]
		}
		if err = rows.Scan(p...); err != nil {
			t.Fatal(err)
		}
		got = append(got, v)
	}
	if len(got) != 2 {
		t.Fatalf("%d rows, want 2", len(got))
	}
	first := got[0]
	want := []any{"2026-12-09T01:00:05.000Z", "req-1", "s-1", "p-1", "8254c329a92850f6d539dd376f4816ee2764517da5e0235514af433164480d7a", "claude",
		int64(1), int64(1150), int64(100), int64(1000), int64(50), int64(20), int64(5), int64(1170), int64(1500), int64(300), int64(1), int64(429)}
	for i := range want {
		if first[i] != want[i] {
			t.Fatalf("first row column %d = %#v, want %#v", i, first[i], want[i])
		}
	}
	second := got[1]
	if second[0] != "2026-12-09T01:00:05.120Z" {
		t.Fatalf("second ts = %v", second[0])
	}
	for _, i := range []int{1, 2, 3, 4, 5, 15, 17} { // request_id, session, parent, key, provider, ttft, fail_status
		if second[i] != nil {
			t.Fatalf("second row column %d = %#v, want NULL", i, second[i])
		}
	}
}

// The text order of calls.ts is its time order, also across a whole second.
func TestCallTimeLayoutSortsAsTime(t *testing.T) {
	a := time.Date(2026, 12, 9, 1, 0, 5, 0, time.UTC).Format(CallTimeLayout)
	b := time.Date(2026, 12, 9, 1, 0, 5, 100_000_000, time.UTC).Format(CallTimeLayout)
	if !(a < b) {
		t.Fatalf("%q sorts after %q", a, b)
	}
}

func TestOpenReadOnlyReadsPartsAndRefusesWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"model":"m","system":"sys","tools":[{"name":"Bash"}],"messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"one"}]}`)
	if err = s.Insert(&Record{Time: time.Now(), Method: "POST", URL: "/v1/messages", Status: 200, Body: body}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB().Exec("PRAGMA journal_mode=DELETE"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	before, _ := os.ReadFile(path)

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	ctx := context.Background()
	parts, err := ro.Parts(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	wantKeys := []StoredPart{{Key: "system"}, {Key: "tools"}, {Key: "messages", Index: 0}, {Key: "messages", Index: 1}, {Key: "messages", Index: 2}}
	if len(parts) != len(wantKeys) {
		t.Fatalf("%d parts, want %d", len(parts), len(wantKeys))
	}
	wantData := []string{`"sys"`, `[{"name":"Bash"}]`, `{"role":"user","content":"one"}`, `{"role":"assistant","content":"two"}`, `{"role":"user","content":"one"}`}
	for i, p := range parts {
		if p.Key != wantKeys[i].Key || p.Index != wantKeys[i].Index {
			t.Fatalf("part %d = %s[%d], want %s[%d]", i, p.Key, p.Index, wantKeys[i].Key, wantKeys[i].Index)
		}
		data, errData := ro.PartData(ctx, p.Hash)
		if errData != nil {
			t.Fatal(errData)
		}
		if string(data) != wantData[i] {
			t.Fatalf("part %d data = %s, want %s", i, data, wantData[i])
		}
	}
	if parts[2].Hash != parts[4].Hash {
		t.Fatal("identical messages got different hashes")
	}
	if _, err = ro.Parts(ctx, 99); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("Parts(99) error = %v, want sql.ErrNoRows", err)
	}
	if _, err = ro.DB().Exec("DELETE FROM requests"); err == nil {
		t.Fatal("a write through the read-only store succeeded")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("the database file changed")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("the folder holds %d files, want 1", len(entries))
	}
}

func TestOpenReadOnlyFailsOnMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.sqlite")
	if _, err := OpenReadOnly(path); err == nil {
		t.Fatal("OpenReadOnly created a database")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stat after OpenReadOnly: %v", err)
	}
}

// reqlogapi's SQL guard reads its TEMP views keys and threads also when SQLite
// reports them in database main, which it does for a GROUP BY alias of a view
// column joined with a main table. That is safe only while the request log
// has no table, view or index of either name.
func TestSchemaLeavesKeysAndThreadsToTheAPIViews(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "log.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var n int
	if err = s.DB().QueryRow("SELECT count(name) FROM sqlite_master WHERE lower(name) IN ('keys', 'threads', 'json_each')").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("the request log has %d objects named keys, threads or json_each; reqlogapi's guard would let SQL read them", n)
	}
}
