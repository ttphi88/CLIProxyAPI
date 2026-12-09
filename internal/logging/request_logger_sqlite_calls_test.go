package logging

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// With the calls queue full, LogCall returns at once, drops the call and
// logs one warning.
func TestLogCallDropsWhenQueueFull(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	l := &SQLiteRequestLogger{calls: make(chan *reqlogdb.Call, 1)} // no writer: the queue stays full
	l.calls <- &reqlogdb.Call{RequestID: "queued", Model: "m"}

	done := make(chan struct{})
	go func() {
		l.LogCall(&reqlogdb.Call{RequestID: "full-queue", Model: "m"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("LogCall blocked on a full queue")
	}
	if n := len(l.calls); n != 1 {
		t.Fatalf("queue holds %d calls, want the 1 it held before", n)
	}
	var warnings []string
	for _, e := range hook.AllEntries() {
		if e.Level == log.WarnLevel {
			warnings = append(warnings, e.Message)
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "request_id=full-queue") {
		t.Fatalf("warnings = %q, want one naming request_id=full-queue", warnings)
	}
}

// When a calls insert fails, the writer logs a warning and still writes the
// next batches: a request's rows and another call.
func TestWriterContinuesAfterFailedCallsInsert(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	store, err := reqlogdb.Open(filepath.Join(t.TempDir(), "log.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if _, err = store.DB().Exec(`CREATE TRIGGER fail_call BEFORE INSERT ON calls WHEN NEW.model = 'boom'
		BEGIN SELECT RAISE(ABORT, 'calls insert failed'); END`); err != nil {
		t.Fatal(err)
	}
	l := &SQLiteRequestLogger{store: store, queue: make(chan []*reqlogdb.Record, 4), calls: make(chan *reqlogdb.Call, 4)}
	l.LogCall(&reqlogdb.Call{Time: time.Now(), RequestID: "bad", Model: "boom"})
	l.enqueue(&reqlogdb.Record{Time: time.Now(), RequestID: "next", Method: "POST", URL: "/v1/messages", Status: 200})
	l.LogCall(&reqlogdb.Call{Time: time.Now(), RequestID: "next", Model: "ok"})
	close(l.queue)
	close(l.calls)
	l.writer() // returns once both queues are drained

	var rows, calls int
	if err = store.DB().QueryRow(`SELECT (SELECT count(*) FROM requests WHERE request_id = 'next'),
		(SELECT count(*) FROM calls WHERE request_id = 'next')`).Scan(&rows, &calls); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || calls != 1 {
		t.Fatalf("after the failed insert: %d request rows and %d calls of the next batches, want 1 and 1", rows, calls)
	}
	var warned bool
	for _, e := range hook.AllEntries() {
		warned = warned || (e.Level == log.WarnLevel && strings.Contains(e.Message, "calls insert failed") && strings.Contains(e.Message, "request_id=bad"))
	}
	if !warned {
		t.Fatal("no warning names the failed calls insert")
	}
}

// While the writer is stalled, 20 requests each with one call leave all 20
// request rows and all 20 calls: calls don't take the slots request rows
// need.
func TestCallsDontTakeRequestRowSlots(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	path := filepath.Join(t.TempDir(), "log.sqlite")
	l, err := NewSQLiteRequestLogger(path)
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	ctx := context.Background()
	lock, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = lock.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil { // the writer stalls on its next insert
		t.Fatal(err)
	}
	const requests = 20
	for i := 1; i <= requests; i++ {
		id := fmt.Sprintf("req-%02d", i)
		l.LogCall(&reqlogdb.Call{Time: time.Now(), RequestID: id, Model: "m"})
		l.enqueue(&reqlogdb.Record{Time: time.Now(), RequestID: id, Method: "POST", URL: "/v1/messages", Status: 200, Body: []byte(`{}`)})
	}
	if _, err = lock.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	_ = lock.Close()
	for _, e := range hook.AllEntries() {
		if strings.Contains(e.Message, "dropped") {
			t.Errorf("logged while the writer was stalled: %s", e.Message)
		}
	}
	var rows, calls int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err = other.QueryRow(`SELECT (SELECT count(*) FROM requests), (SELECT count(*) FROM calls)`).Scan(&rows, &calls); err != nil {
			t.Fatal(err)
		}
		if rows == requests && calls == requests {
			return
		}
	}
	t.Fatalf("request rows stored: %d of %d, calls stored: %d of %d", rows, requests, calls, requests)
}
