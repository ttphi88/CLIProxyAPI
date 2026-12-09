package logging

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// With the writer's queue full, LogCall returns at once, drops the call and
// logs one warning.
func TestLogCallDropsWhenQueueFull(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	l := &SQLiteRequestLogger{queue: make(chan writeBatch, 1)} // no writer: the queue stays full
	l.queue <- writeBatch{rows: []*reqlogdb.Record{{Method: "POST", URL: "/v1/messages"}}}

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
	if n := len(l.queue); n != 1 {
		t.Fatalf("queue holds %d batches, want the 1 it held before", n)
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
	l := &SQLiteRequestLogger{store: store, queue: make(chan writeBatch, 4)}
	l.LogCall(&reqlogdb.Call{Time: time.Now(), RequestID: "bad", Model: "boom"})
	l.enqueue(&reqlogdb.Record{Time: time.Now(), RequestID: "next", Method: "POST", URL: "/v1/messages", Status: 200})
	l.LogCall(&reqlogdb.Call{Time: time.Now(), RequestID: "next", Model: "ok"})
	close(l.queue)
	l.writer() // returns once the queue is drained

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
