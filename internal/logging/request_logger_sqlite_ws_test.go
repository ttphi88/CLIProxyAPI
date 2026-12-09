package logging

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const wsTestClientKey = "sk-ws-turn-test-client"

var wsTestHeaders = map[string][]string{
	"Authorization": {"Bearer " + wsTestClientKey},
	"Session-Id":    {"ws-turn-session"},
	"Upgrade":       {"websocket"},
}

// wsEvent writes one timeline event the way the Responses WebSocket handler
// does (formatWebsocketTimelineEvent): two header lines, the payload, a newline.
func wsEvent(ts, kind, payload string) string {
	return "Timestamp: " + ts + "\nEvent: websocket." + kind + "\n" + payload + "\n"
}

// wsTimeline joins events with "\n" and trims the result, as the handler does
// before it hands the timeline to the request logger.
func wsTimeline(events ...string) string {
	return strings.TrimSpace(strings.Join(events, "\n"))
}

type wsTestLog struct {
	t      *testing.T
	logger *SQLiteRequestLogger
	read   *reqlogdb.Store
	n      int
}

func newWSTestLog(t *testing.T) *wsTestLog {
	t.Helper()
	path := filepath.Join(t.TempDir(), "requests.sqlite")
	logger, err := NewSQLiteRequestLogger(path)
	if err != nil {
		t.Fatal(err)
	}
	read, err := reqlogdb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = read.Close() })
	return &wsTestLog{t: t, logger: logger, read: read}
}

// connection logs a finished WebSocket connection with the given timeline, the
// way the middleware does: an empty response and the timeline beside it.
func (w *wsTestLog) connection(requestID, timeline string) {
	w.t.Helper()
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	if err := w.logger.LogRequest("/v1/responses", "GET", wsTestHeaders, nil, 101, nil, nil, []byte(timeline), nil, nil, nil, nil, requestID, start, time.Time{}); err != nil {
		w.t.Fatal(err)
	}
}

// flush waits until the writer has stored everything logged so far: it logs
// one more request and waits for its row, since the writer stores in order.
func (w *wsTestLog) flush() {
	w.t.Helper()
	w.n++
	id := "flush-" + string(rune('a'+w.n))
	if err := w.logger.LogRequest("/v1/models", "POST", nil, []byte(`{}`), 200, nil, []byte(`{}`), nil, nil, nil, nil, nil, id, time.Now(), time.Time{}); err != nil {
		w.t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var n int
		if err := w.read.DB().QueryRow("SELECT count(*) FROM requests WHERE request_id = ?", id).Scan(&n); err == nil && n == 1 {
			return
		}
	}
	w.t.Fatal("the writer did not store the flush row within 10s")
}

// rows returns the stored rows of one request id, oldest first.
func (w *wsTestLog) rows(requestID string) []*reqlogdb.Record {
	w.t.Helper()
	w.flush()
	q, err := w.read.DB().Query("SELECT id FROM requests WHERE request_id = ? ORDER BY id", requestID)
	if err != nil {
		w.t.Fatal(err)
	}
	var ids []int64
	for q.Next() {
		var id int64
		if err = q.Scan(&id); err != nil {
			w.t.Fatal(err)
		}
		ids = append(ids, id)
	}
	_ = q.Close()
	var out []*reqlogdb.Record
	for _, id := range ids {
		r, errGet := w.read.Get(id)
		if errGet != nil {
			w.t.Fatal(errGet)
		}
		out = append(out, r)
	}
	return out
}

func wsTestTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func TestWSTurnRowsPerTurn(t *testing.T) {
	frames := []string{
		`{"type":"response.create","model":"gpt-5.5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"turn one"}]}]}`,
		`{"type":"response.create","model":"gpt-5.4","previous_response_id":"resp_1","input":[{"type":"function_call_output","call_id":"c1","output":"done"}]}`,
		`{"type":"response.create","model":"gpt-5.5-mini","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"turn three"}]}]}`,
	}
	turnEvents := [][]string{
		{
			wsEvent("2026-12-08T10:00:01.5+07:00", "response", `{"type":"response.created","response":{"id":"resp_1"}}`),
			wsEvent("2026-12-08T10:00:02.25+07:00", "response", `{"type":"response.completed","response":{"id":"resp_1"}}`),
		},
		{
			// A pretty-printed payload with a blank line must stay one event.
			wsEvent("2026-12-08T10:00:05.1+07:00", "response", "{\n\n  \"type\": \"response.created\"\n}"),
			wsEvent("2026-12-08T10:00:07.4+07:00", "response", `{"type":"response.completed","response":{"id":"resp_2"}}`),
		},
		{
			wsEvent("2026-12-08T10:00:09.75+07:00", "response", `{"type":"response.completed","response":{"id":"resp_3"}}`),
			// Disconnect text is not JSON and may hold anything, even a fake header.
			wsEvent("2026-12-08T10:00:12+07:00", "disconnect", "read tcp: reset\n\nTimestamp: not a time\nEvent: websocket.request\n{}"),
		},
	}
	requestTimes := []string{"2026-12-08T10:00:01.000+07:00", "2026-12-08T10:00:05+07:00", "2026-12-08T10:00:09.5+07:00"}
	wantDurations := []time.Duration{1250 * time.Millisecond, 2400 * time.Millisecond, 250 * time.Millisecond}
	var all []string
	for i, frame := range frames {
		all = append(all, wsEvent(requestTimes[i], "request", frame))
		all = append(all, turnEvents[i]...)
	}

	w := newWSTestLog(t)
	w.connection("ws-three-turns", wsTimeline(all...))
	rows := w.rows("ws-three-turns")
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want the GET row and 3 WS rows", len(rows))
	}
	conn := rows[0]
	sum := sha256.Sum256([]byte(wsTestClientKey))
	if conn.Method != "GET" || conn.URL != "/v1/responses" || conn.KeyHash != hex.EncodeToString(sum[:]) {
		t.Fatalf("connection row: method %q url %q key_hash %q", conn.Method, conn.URL, conn.KeyHash)
	}
	if len(conn.Response) != 0 {
		t.Fatalf("connection row response = %q, want empty: every event belongs to a turn", conn.Response)
	}
	if bytes.Contains(conn.Headers, []byte(wsTestClientKey)) || !bytes.Contains(conn.Headers, []byte("Session-Id")) {
		t.Fatalf("connection headers = %s", conn.Headers)
	}
	wantModels := []string{"gpt-5.5", "gpt-5.4", "gpt-5.5-mini"}
	for i, r := range rows[1:] {
		if r.Method != "WS" || r.RequestID != "ws-three-turns" || r.URL != "/v1/responses" {
			t.Errorf("turn %d: method %q request_id %q url %q", i+1, r.Method, r.RequestID, r.URL)
		}
		if r.KeyHash != conn.KeyHash || !bytes.Equal(r.Headers, conn.Headers) {
			t.Errorf("turn %d: key_hash %q headers %s, want the connection's", i+1, r.KeyHash, r.Headers)
		}
		if want := wsTestTime(t, requestTimes[i]); !r.Time.Equal(want) {
			t.Errorf("turn %d: ts %s, want %s", i+1, r.Time, want)
		}
		if r.Duration != wantDurations[i] {
			t.Errorf("turn %d: duration %s, want %s", i+1, r.Duration, wantDurations[i])
		}
		if r.Model != wantModels[i] {
			t.Errorf("turn %d: model %q, want %q", i+1, r.Model, wantModels[i])
		}
		if r.Status != 200 {
			t.Errorf("turn %d: status %d, want 200", i+1, r.Status)
		}
		if string(r.Body) != frames[i] {
			t.Errorf("turn %d: body\n%s\nwant\n%s", i+1, r.Body, frames[i])
		}
		if want := wsTimeline(turnEvents[i]...); string(r.Response) != want {
			t.Errorf("turn %d: response\n%q\nwant\n%q", i+1, r.Response, want)
		}
	}
}

func TestWSTurnStatus(t *testing.T) {
	cases := []struct {
		name   string
		events []string
		want   int
	}{
		{"error with a status", []string{
			wsEvent("2026-12-08T10:00:01Z", "response", `{"type":"error","status":429,"error":{"message":"slow down"}}`)}, 429},
		{"error with a status_code", []string{
			wsEvent("2026-12-08T10:00:01Z", "response", `{"type":"error","status_code":401,"error":{"message":"no"}}`)}, 401},
		{"error without a status", []string{
			wsEvent("2026-12-08T10:00:01Z", "response", `{"type":"response.created"}`),
			wsEvent("2026-12-08T10:00:02Z", "response", `{"type":"error","error":{"message":"boom"}}`)}, 500},
		{"response.failed", []string{
			wsEvent("2026-12-08T10:00:01Z", "response", `{"type":"response.failed","response":{"status":"failed"}}`)}, 502},
		{"disconnect mid-turn", []string{
			wsEvent("2026-12-08T10:00:01Z", "response", `{"type":"response.created"}`),
			wsEvent("2026-12-08T10:00:02Z", "disconnect", "websocket: close 1006 (abnormal closure)")}, 0},
		{"no events after the frame", nil, 0},
		{"the first ending event decides", []string{
			wsEvent("2026-12-08T10:00:01Z", "response", `{"type":"response.completed"}`),
			wsEvent("2026-12-08T10:00:02Z", "response", `{"type":"error","status":400,"error":{"code":"previous_response_not_found"}}`)}, 200},
	}
	w := newWSTestLog(t)
	for i, c := range cases {
		id := "ws-status-" + string(rune('a'+i))
		events := append([]string{wsEvent("2026-12-08T10:00:00Z", "request", `{"type":"response.create","model":"m","input":[]}`)}, c.events...)
		w.connection(id, wsTimeline(events...))
		rows := w.rows(id)
		if len(rows) != 2 {
			t.Fatalf("%s: got %d rows, want 2", c.name, len(rows))
		}
		if rows[1].Status != c.want {
			t.Errorf("%s: status %d, want %d", c.name, rows[1].Status, c.want)
		}
	}
}

func TestWSTurnEventsBeforeFirstRequest(t *testing.T) {
	before := []string{
		wsEvent("2026-12-08T10:00:00Z", "response", `{"type":"session.created"}`),
		wsEvent("2026-12-08T10:00:00.5Z", "disconnect", "upstream hiccup"),
	}
	frame := `{"type":"response.create","model":"m","input":[{"type":"message","role":"user","content":"hi"}]}`
	turn := []string{wsEvent("2026-12-08T10:00:02Z", "response", `{"type":"response.completed"}`)}
	w := newWSTestLog(t)
	w.connection("ws-before", wsTimeline(append(append(before, wsEvent("2026-12-08T10:00:01Z", "request", frame)), turn...)...))
	rows := w.rows("ws-before")
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if want := wsTimeline(before...); string(rows[0].Response) != want {
		t.Fatalf("GET row response\n%q\nwant\n%q", rows[0].Response, want)
	}
	if string(rows[1].Body) != frame || string(rows[1].Response) != wsTimeline(turn...) {
		t.Fatalf("turn row body %s response %q", rows[1].Body, rows[1].Response)
	}
}

func TestWSTurnUnparsableTimelineStoredWhole(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	// An upstream change of the event header: not something the split knows.
	timeline := "Time: 2026-12-08T10:00:00Z\nEvent: websocket.request\n{\"type\":\"response.create\"}\n\nTime: 2026-12-08T10:00:01Z\nEvent: websocket.response\n{\"type\":\"response.completed\"}"
	w := newWSTestLog(t)
	w.connection("ws-garbled", timeline)
	rows := w.rows("ws-garbled")
	if len(rows) != 1 || rows[0].Method != "GET" {
		t.Fatalf("got %d rows, want only the GET row", len(rows))
	}
	if string(rows[0].Response) != timeline {
		t.Fatalf("GET row response\n%q\nwant the whole timeline", rows[0].Response)
	}
	warnings := 0
	for _, e := range hook.AllEntries() {
		if e.Level == log.WarnLevel && strings.Contains(e.Message, "ws-garbled") {
			warnings++
		}
	}
	if warnings != 1 {
		t.Fatalf("%d warnings about the timeline, want 1", warnings)
	}
}

func TestWSTurnRowsInOneTransaction(t *testing.T) {
	w := newWSTestLog(t)
	if _, err := w.read.DB().Exec(`CREATE TRIGGER fail_ws BEFORE INSERT ON requests WHEN NEW.method = 'WS'
		BEGIN SELECT RAISE(ABORT, 'turn insert failed'); END`); err != nil {
		t.Fatal(err)
	}
	w.connection("ws-atomic", wsTimeline(
		wsEvent("2026-12-08T10:00:00Z", "request", `{"type":"response.create","model":"m","input":[]}`),
		wsEvent("2026-12-08T10:00:01Z", "response", `{"type":"response.completed"}`),
	))
	if rows := w.rows("ws-atomic"); len(rows) != 0 {
		t.Fatalf("a failed turn insert left %d row(s) (first: %s), want none", len(rows), rows[0].Method)
	}
}

// A turn ends at its ending event: an error for a stale frame, logged later in
// the same turn, changes neither its status nor its duration.
func TestWSTurnDurationEndsAtEndingEvent(t *testing.T) {
	w := newWSTestLog(t)
	w.connection("ws-stale", wsTimeline(
		wsEvent("2026-12-08T10:00:00Z", "request", `{"model":"m","input":[]}`),
		wsEvent("2026-12-08T10:00:01Z", "response", `{"type":"response.completed"}`),
		wsEvent("2026-12-08T10:00:30Z", "response", `{"type":"error","status":400,"error":{"code":"previous_response_not_found"}}`),
	))
	rows := w.rows("ws-stale")
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[1].Status != 200 || rows[1].Duration != time.Second {
		t.Fatalf("WS row status=%d duration=%s, want 200 and 1s", rows[1].Status, rows[1].Duration)
	}
}

// Splitting a long connection's timeline allocates the rows, not more copies
// of the timeline: the middleware already hands the logger a private copy.
func TestWSTurnSplitDoesNotCopyTimeline(t *testing.T) {
	var b strings.Builder
	base := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	pad := strings.Repeat("x", 4000)
	for i := 0; i < 2000; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		b.WriteString(wsEvent(ts.Format(time.RFC3339Nano), "request", `{"model":"m","input":[]}`) + "\n")
		b.WriteString(wsEvent(ts.Add(500*time.Millisecond).Format(time.RFC3339Nano), "response", `{"type":"response.completed","pad":"`+pad+`"}`) + "\n")
	}
	timeline := []byte(strings.TrimSpace(b.String()))
	l := &SQLiteRequestLogger{queue: make(chan []*reqlogdb.Record, 1)} // no writer: the batch stays queued
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := l.LogRequest("/v1/responses", "GET", wsTestHeaders, nil, 101, nil, nil, timeline, nil, nil, nil, nil, "ws-copies", base, time.Time{}); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	batch := <-l.queue
	if len(batch) != 2001 {
		t.Fatalf("batch has %d rows, want 2001", len(batch))
	}
	alloc := after.TotalAlloc - before.TotalAlloc
	if ratio := float64(alloc) / float64(len(timeline)); ratio > 0.5 {
		t.Fatalf("splitting a %d-byte timeline allocated %d bytes (%.1fx), want under 0.5x", len(timeline), alloc, ratio)
	}
}
