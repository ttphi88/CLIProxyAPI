package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogapi/fixture"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
)

// The backfill copies exactly the CPAMP events older than the first calls row,
// with their session, key, model and tokens, and a second run copies nothing.
func TestBackfillCalls(t *testing.T) {
	dir := t.TempDir()
	exp, err := fixture.Write(fixture.Options{Dir: dir, Anchor: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC), Location: time.UTC})
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "requests.sqlite")
	data, err := os.ReadFile(filepath.Join(dir, fixture.RequestLogFile))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(logPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	usagePath := filepath.Join(dir, fixture.UsageFile)
	store, err := reqlogdb.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	db := store.DB()
	var first string
	var before int
	if err = db.QueryRow("SELECT min(ts), count(*) FROM calls").Scan(&first, &before); err != nil {
		t.Fatal(err)
	}
	firstTime, _ := time.Parse(time.RFC3339Nano, first)

	usage, err := sql.Open("sqlite3", "file:"+usagePath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = usage.Close() }()
	var older int
	if err = usage.QueryRow("SELECT count(*) FROM usage_events WHERE timestamp_ms < ?", firstTime.UnixMilli()).Scan(&older); err != nil {
		t.Fatal(err)
	}
	if older != exp.BackfillEvents || older == 0 {
		t.Fatalf("the fixture has %d events before the first call, expected.json says %d", older, exp.BackfillEvents)
	}

	n, err := backfillCalls(context.Background(), store, usagePath)
	if err != nil {
		t.Fatal(err)
	}
	if n != older {
		t.Fatalf("inserted %d, want %d", n, older)
	}
	var after, atOrAfter int
	if err = db.QueryRow("SELECT count(*), sum(ts >= ?) FROM calls", first).Scan(&after, &atOrAfter); err != nil {
		t.Fatal(err)
	}
	if after != before+older || atOrAfter != before {
		t.Fatalf("%d calls (%d at or after the first), want %d (%d)", after, atOrAfter, before+older, before)
	}

	// Each new row carries its event's session, key hash, model and tokens.
	events, err := usage.Query(`SELECT timestamp_ms, coalesce(session_id, ''), api_key_hash, model, normalized_total_input_tokens,
		normalized_cache_read_tokens, output_tokens, total_tokens FROM usage_events WHERE timestamp_ms < ? ORDER BY timestamp_ms`, firstTime.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = events.Close() }()
	checked := 0
	for events.Next() {
		var ms, input, read, output, total int64
		var session, key, model string
		if err = events.Scan(&ms, &session, &key, &model, &input, &read, &output, &total); err != nil {
			t.Fatal(err)
		}
		var got int
		err = db.QueryRow(`SELECT count(*) FROM calls WHERE ts = ? AND coalesce(session_id, '') = ? AND key_hash = ? AND model = ?
			AND input_tokens = ? AND cache_read_tokens = ? AND output_tokens = ? AND total_tokens = ?`,
			time.UnixMilli(ms).UTC().Format(reqlogdb.CallTimeLayout), session, key, model, input, read, output, total).Scan(&got)
		if err != nil || got != 1 {
			t.Fatalf("event at %d (session %q, model %s): %d matching calls rows (%v), want 1", ms, session, model, got, err)
		}
		checked++
	}
	if checked != older {
		t.Fatalf("checked %d events, want %d", checked, older)
	}

	if n, err = backfillCalls(context.Background(), store, usagePath); err != nil || n != 0 {
		t.Fatalf("second run inserted %d (%v), want 0", n, err)
	}
}
