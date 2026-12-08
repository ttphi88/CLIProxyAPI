package reqlogdb

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"
)

func TestSplitJoinRoundTrip(t *testing.T) {
	cases := []string{
		`{"model":"claude-opus-5-5","system":[{"type":"text","text":"sys"}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"yo"}]}],"tools":[{"name":"Bash"}],"stream":true}`,
		`{"model":"gpt-5.5","instructions":"be brief","input":[{"role":"user","content":[{"type":"input_text","text":"hello"}]}]}`,
		`{"model":"gpt-5.5","input":"plain string input"}`,
		`{"model":"x","messages":[]}`,
		`{"contents":[{"parts":[{"text":"a"}]}],"systemInstruction":{"parts":[{"text":"s"}]}}`,
		`not json`,
		`[1,2,3]`,
		``,
	}
	for _, c := range cases {
		head, parts := Split([]byte(c))
		got, err := Join(head, parts)
		if err != nil {
			t.Fatalf("Join(%s): %v", c, err)
		}
		if !bytes.Equal(got, []byte(c)) {
			t.Fatalf("round trip changed body\nwant %s\ngot  %s", c, got)
		}
	}
}

func TestStoreDeduplicatesHistory(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "log.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	first := []byte(`{"model":"m","system":"sys","messages":[{"role":"user","content":"one"}]}`)
	second := []byte(`{"model":"m","system":"sys","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"}]}`)
	for _, body := range [][]byte{first, second} {
		if err = s.Insert(&Record{Time: time.Now(), Method: "POST", URL: "/v1/messages", Status: 200, Body: body, Response: []byte("event: x\n\n")}); err != nil {
			t.Fatal(err)
		}
	}
	var blobs int
	if err = s.DB().QueryRow("SELECT count(*) FROM blobs").Scan(&blobs); err != nil {
		t.Fatal(err)
	}
	if blobs != 3 { // "sys", message one, message two
		t.Fatalf("blobs = %d, want 3", blobs)
	}
	r, err := s.Get(2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(r.Body, second) || string(r.Response) != "event: x\n\n" {
		t.Fatalf("Get(2) = %s / %q", r.Body, r.Response)
	}
}

// A WebSocket connection's row and its turn rows go in one InsertBatch: when
// one insert fails, nothing of the batch is stored, blobs included.
func TestWSTurnInsertBatchStoresAllOrNone(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "log.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err = s.DB().Exec(`CREATE TRIGGER fail_ws BEFORE INSERT ON requests WHEN NEW.method = 'WS' AND NEW.model = 'boom'
		BEGIN SELECT RAISE(ABORT, 'turn insert failed'); END`); err != nil {
		t.Fatal(err)
	}
	conn := &Record{Time: time.Now(), RequestID: "conn", Method: "GET", URL: "/v1/responses", Status: 101}
	turn := func(model string) *Record {
		return &Record{Time: time.Now(), RequestID: "conn", Method: "WS", URL: "/v1/responses", Status: 200, Model: model,
			Body: []byte(`{"type":"response.create","model":"` + model + `","input":[{"role":"user","content":"only in this batch"}]}`)}
	}
	if err = s.InsertBatch([]*Record{conn, turn("ok"), turn("boom")}); err == nil {
		t.Fatal("InsertBatch succeeded although the trigger aborts the last turn")
	}
	var rows, blobs int
	if err = s.DB().QueryRow("SELECT (SELECT count(*) FROM requests), (SELECT count(*) FROM blobs)").Scan(&rows, &blobs); err != nil {
		t.Fatal(err)
	}
	if rows != 0 || blobs != 0 {
		t.Fatalf("after a failed batch: %d rows and %d blobs stored, want none", rows, blobs)
	}
	if err = s.InsertBatch([]*Record{conn, turn("ok"), turn("ok2")}); err != nil {
		t.Fatal(err)
	}
	if err = s.DB().QueryRow("SELECT count(*) FROM requests").Scan(&rows); err != nil || rows != 3 {
		t.Fatalf("after a good batch: %d rows (err %v), want 3", rows, err)
	}
}
