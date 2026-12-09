package reqlogapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

// A call pairs with the latest row of its request_id at or before it, by
// parsed time: "10:00:05Z" sorts after "10:00:05.4Z" as text but is earlier.
func TestPairRows(t *testing.T) {
	rows := []rowMeta{
		{ID: 1, RequestID: "conn", Method: "GET", TS: "2026-12-09T10:00:00Z"},
		{ID: 2, RequestID: "conn", Method: "WS", TS: "2026-12-09T10:00:05Z"},
		{ID: 3, RequestID: "conn", Method: "WS", TS: "2026-12-09T10:00:05.4Z"},
		{ID: 4, RequestID: "other", Method: "POST", TS: "2026-12-09T10:00:01Z"},
	}
	cases := []struct {
		requestID, ts string
		want          RowID
	}{
		{"conn", "2026-12-09T10:00:05.500Z", 3},
		{"conn", "2026-12-09T10:00:05.400Z", 3},
		{"conn", "2026-12-09T10:00:05.100Z", 2},
		{"conn", "2026-12-09T10:00:04.000Z", 1},
		{"conn", "2026-12-09T09:59:59.000Z", 0},
		{"other", "2026-12-09T10:00:09.000Z", 4},
		{"none", "2026-12-09T10:00:09.000Z", 0},
		{"", "2026-12-09T10:00:09.000Z", 0},
	}
	// calls.ts keeps milliseconds and requests.ts keeps more: a call stored at
	// .592Z that started at .592719 pairs with its row at .592419.
	rows = append(rows, rowMeta{ID: 7, RequestID: "r1", Method: "POST", TS: "2026-12-09T04:52:52.592419Z"},
		rowMeta{ID: 8, RequestID: "ws", Method: "GET", TS: "2026-12-09T04:52:50Z"},
		rowMeta{ID: 9, RequestID: "ws", Method: "WS", TS: "2026-12-09T04:52:51.5Z"},
		rowMeta{ID: 10, RequestID: "ws", Method: "WS", TS: "2026-12-09T04:52:52.5Z"},
		rowMeta{ID: 11, RequestID: "ws", Method: "WS", TS: "2026-12-09T04:52:53.000999Z"})
	cases = append(cases, []struct {
		requestID, ts string
		want          RowID
	}{
		{"r1", "2026-12-09T04:52:52.592Z", 7},
		{"r1", "2026-12-09T04:52:52.591Z", 0},
		{"ws", "2026-12-09T04:52:53.000Z", 11}, // its own WS turn, not the one before
		{"ws", "2026-12-09T04:52:52.999Z", 10},
	}...)
	var calls []threadCall
	for _, c := range cases {
		calls = append(calls, threadCall{call: reqlogdb.Call{RequestID: c.requestID, Time: at(c.ts)}})
	}
	got := pairRows(calls, rows)
	for i, c := range cases {
		if got[i].row != c.want {
			t.Errorf("call %s at %s paired with row %d, want %d", c.requestID, c.ts, got[i].row, c.want)
		}
	}
}

// formatCase is two consecutive request bodies of one format, the items the
// second one adds, and a stored response with the items it holds.
type formatCase struct {
	format         format
	method, url    string
	prev, cur      string
	wantNew        []Item
	response       string
	wantOutput     []Item
	wantNewGapKind GapKind
}

func formatCases() map[string]formatCase {
	return map[string]formatCase{
		"anthropic messages, a repeated identical message": {
			format: anthropicMessages, method: "POST", url: "/v1/messages",
			prev: `{"model":"m","system":"s","messages":[{"role":"user","content":"again"}]}`,
			cur:  `{"model":"m","system":"s","messages":[{"role":"user","content":"again"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"a.txt"},{"type":"text","text":"again"}]},{"role":"user","content":"again"}]}`,
			wantNew: []Item{{Kind: ItemToolCall, Name: "Bash", Text: `{"command":"ls"}`}, {Kind: ItemToolResult, Text: "a.txt"},
				{Kind: ItemUserText, Text: "again"}, {Kind: ItemUserText, Text: "again"}},
			wantNewGapKind: GapTool,
			response: "event: message_start\ndata: {\"type\":\"message_start\"}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t2\",\"name\":\"Read\",\"input\":{}}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"a.txt\\\"}\"}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Reading \"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"it.\"}}\n\n",
			wantOutput: []Item{{Kind: ItemAssistantText, Text: "Reading it."}, {Kind: ItemToolCall, Name: "Read", Text: `{"path":"a.txt"}`}},
		},
		"openai responses, a repeated identical tool output": {
			format: openAIResponses, method: "POST", url: "/backend-api/codex/responses",
			prev:           `{"model":"m","instructions":"i","input":[{"type":"function_call_output","call_id":"c1","output":"same"}]}`,
			cur:            `{"model":"m","instructions":"i","input":[{"type":"function_call_output","call_id":"c1","output":"same"},{"type":"function_call_output","call_id":"c1","output":"same"},{"role":"user","content":[{"type":"input_text","text":"next"}]}]}`,
			wantNew:        []Item{{Kind: ItemToolResult, Text: "same"}, {Kind: ItemUserText, Text: "next"}},
			wantNewGapKind: GapTool,
			response: "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"reasoning\",\"summary\":[]}}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"reasoning\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"think\"}]},{\"type\":\"function_call\",\"name\":\"shell\",\"arguments\":\"{}\",\"call_id\":\"c2\"},{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}]}}\n\n",
			wantOutput: []Item{{Kind: ItemReasoning, Text: "think"}, {Kind: ItemToolCall, Name: "shell", Text: "{}"}, {Kind: ItemAssistantText, Text: "done"}},
		},
		"responses websocket, a frame resending its history with a repeated item": {
			format: openAIResponsesWS, method: "WS", url: "/v1/responses",
			prev:           `{"type":"response.create","input":[{"role":"user","content":"again"}]}`,
			cur:            `{"type":"response.create","input":[{"role":"user","content":"again"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]},{"role":"user","content":"again"}]}`,
			wantNew:        []Item{{Kind: ItemAssistantText, Text: "ok"}, {Kind: ItemUserText, Text: "again"}},
			wantNewGapKind: GapUser,
			response: "Timestamp: 2026-12-09T10:00:00Z\nEvent: websocket.response\n{\"type\":\"response.created\"}\n\n" +
				"Timestamp: 2026-12-09T10:00:01Z\nEvent: websocket.response\n{\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"fine\"}]}]}}",
			wantOutput: []Item{{Kind: ItemAssistantText, Text: "fine"}},
		},
		"responses websocket, a frame with previous_response_id": {
			format: openAIResponsesWS, method: "WS", url: "/v1/responses",
			prev:           `{"type":"response.create","input":[{"role":"user","content":"first"}]}`,
			cur:            `{"type":"response.create","previous_response_id":"r1","input":[{"type":"function_call_output","call_id":"c","output":"x"},{"type":"function_call_output","call_id":"d","output":"y"}]}`,
			wantNew:        []Item{{Kind: ItemToolResult, Text: "x"}, {Kind: ItemToolResult, Text: "y"}},
			wantNewGapKind: GapTool,
			response:       "Timestamp: 2026-12-09T10:00:01Z\nEvent: websocket.response\n{\"type\":\"response.completed\",\"response\":{\"output\":[]}}",
			wantOutput:     nil,
		},
		"openai chat, a repeated identical message": {
			format: openAIChat, method: "POST", url: "/v1/chat/completions?x=1",
			prev: `{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"again"}]}`,
			cur:  `{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"again"},{"role":"assistant","content":null,"tool_calls":[{"id":"t","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"t","content":"r"},{"role":"user","content":"again"}]}`,
			wantNew: []Item{{Kind: ItemToolCall, Name: "f", Text: "{}"}, {Kind: ItemToolResult, Text: "r"},
				{Kind: ItemUserText, Text: "again"}},
			wantNewGapKind: GapTool,
			response:       `{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"}}]}`,
			wantOutput:     []Item{{Kind: ItemAssistantText, Text: "hello"}},
		},
	}
}

// Each format finds new input by position and reads the expected items.
func TestFormats(t *testing.T) {
	store, err := reqlogdb.Open(filepath.Join(t.TempDir(), "log.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	id := int64(0)
	parts := func(body string) []reqlogdb.StoredPart {
		if err := store.Insert(&reqlogdb.Record{Time: time.Now(), Method: "POST", URL: "/x", Body: []byte(body)}); err != nil {
			t.Fatal(err)
		}
		id++
		p, err := store.Parts(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, c := range formatCases() {
		t.Run(name, func(t *testing.T) {
			f, ok := formatFor(c.method, c.url)
			if !ok || f.name != c.format.name {
				t.Fatalf("formatFor(%s %s) = %q, want %q", c.method, c.url, f.name, c.format.name)
			}
			var got []Item
			for _, p := range f.newInput(parts(c.prev), parts(c.cur)) {
				data, err := store.PartData(ctx, p.Hash)
				if err != nil {
					t.Fatal(err)
				}
				items, err := f.input(p.Key, data)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, items...)
			}
			if !slices.Equal(got, c.wantNew) {
				t.Errorf("new input\n got %+v\nwant %+v", got, c.wantNew)
			}
			if k := gapKind(got); k != c.wantNewGapKind {
				t.Errorf("gap kind %s, want %s", k, c.wantNewGapKind)
			}
			out, err := f.output([]byte(c.response))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(out, c.wantOutput) {
				t.Errorf("output\n got %+v\nwant %+v", out, c.wantOutput)
			}
		})
	}
}

// The fixture's WebSocket thread: turns 2 to 4, each paired with its WS row,
// items cut to 40 characters, gaps judged from the new input.
func TestTurnsOnFixtureWebSocketThread(t *testing.T) {
	srv, exp := newTestServer(t)
	te := exp.Turns
	page, err := srv.turns(context.Background(), TurnsRequest{Session: SessionID(exp.WSSession), From: te.From, Limit: te.Limit, ItemChars: te.ItemChars})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != te.Total || page.Next != te.Next || len(page.Turns) != len(te.N) {
		t.Fatalf("total %d next %d turns %d, want %d %d %d", page.Total, page.Next, len(page.Turns), te.Total, te.Next, len(te.N))
	}
	for i, turn := range page.Turns {
		if turn.N != te.N[i] || int64(turn.Row) != te.Row[i] || string(turn.GapKind) != te.GapKind[i] {
			t.Errorf("turn %d: n %d row %d gap %s, want %d %d %s", i, turn.N, turn.Row, turn.GapKind, te.N[i], te.Row[i], te.GapKind[i])
		}
		var want []Item
		for _, it := range te.NewInput[i] {
			want = append(want, Item{Kind: ItemKind(it.Kind), Name: it.Name, Text: it.Text, Truncated: it.Truncated})
		}
		if !slices.Equal(turn.NewInput, want) {
			t.Errorf("turn %d new input\n got %+v\nwant %+v", turn.N, turn.NewInput, want)
		}
	}
}

// Every call of the fixture pairs with a request row of its request_id, also
// the calls whose row falls in the same millisecond after the call's stored
// ts (the row's ts has more digits and the same first 23 characters).
func TestTurnsPairEveryFixtureCall(t *testing.T) {
	srv, _ := newTestServer(t)
	var sameMS int
	if err := srv.store.DB().QueryRow(`SELECT count(*) FROM calls c JOIN requests r USING (request_id)
		WHERE substr(r.ts, 1, 23) = substr(c.ts, 1, 23) AND length(r.ts) > length(c.ts)`).Scan(&sameMS); err != nil {
		t.Fatal(err)
	}
	if sameMS < 3 {
		t.Fatalf("the fixture has %d rows in the same millisecond after their call, want at least 3", sameMS)
	}
	rows, err := srv.store.DB().Query("SELECT DISTINCT session_id FROM calls WHERE session_id IS NOT NULL")
	if err != nil {
		t.Fatal(err)
	}
	var sessions []string
	for rows.Next() {
		var s string
		if err = rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, s)
	}
	_ = rows.Close()
	var turns, unpaired int
	for _, s := range sessions {
		for from := 1; from > 0; {
			page, errTurns := srv.turns(context.Background(), TurnsRequest{Session: SessionID(s), From: from, Limit: maxTurnLimit, ItemChars: 10})
			if errTurns != nil {
				t.Fatal(errTurns)
			}
			for _, turn := range page.Turns {
				turns++
				if turn.Row == 0 {
					unpaired++
					t.Errorf("session %s turn %d (call %d at %s) has no request row", s, turn.N, turn.CallID, turn.Time.Format(time.RFC3339Nano))
				}
			}
			from = page.Next
		}
	}
	if turns == 0 {
		t.Fatal("no turns read")
	}
	t.Logf("%d turns, %d without a row", turns, unpaired)
}

// Turns read each turn's new input parts and its response, nothing else: with
// the long thread's shared tools part gone from the blobs table, its turns
// still come back with content, and so do the rows' response parts.
func TestTurnsReadOnlyWhatTheyShow(t *testing.T) {
	srv, exp := newTestServer(t)
	parts, err := srv.store.Parts(context.Background(), exp.RequestRow)
	if err != nil {
		t.Fatal(err)
	}
	var tools *reqlogdb.StoredPart
	for i := range parts {
		if parts[i].Key == "tools" {
			tools = &parts[i]
		}
	}
	if tools == nil {
		t.Fatalf("row %d has no tools part", exp.RequestRow)
	}
	var seq int
	var name, path string
	if err = srv.store.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	w, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if _, err = w.Exec("DELETE FROM blobs WHERE hash = ?", tools.Hash[:]); err != nil {
		t.Fatal(err)
	}
	page, err := srv.turns(context.Background(), TurnsRequest{Session: SessionID(exp.LongSession), From: 9, Limit: 3, ItemChars: 50})
	if err != nil {
		t.Fatalf("turns without the tools part: %v", err)
	}
	for _, turn := range page.Turns {
		if len(turn.NewInput) == 0 || len(turn.Output) == 0 {
			t.Errorf("turn %d: %d new input items, %d output items, want both", turn.N, len(turn.NewInput), len(turn.Output))
		}
	}
	h := srv.Handler()
	if code, body := do(t, h, http.MethodGet, fmt.Sprintf("/v1/requests/%d/response", exp.RequestRow), testKey, ""); code != http.StatusOK {
		t.Errorf("response part without the tools part: %d %.200s", code, body)
	}
}

// Turns and parts stop at the server's deadline with 504, as queries do.
func TestTurnsAndPartsHaveADeadline(t *testing.T) {
	srv, exp := newTestServer(t)
	srv.queryTimeout = time.Nanosecond
	h := srv.Handler()
	for _, target := range []string{
		"/v1/threads/" + exp.LongSession + "/turns?limit=100",
		fmt.Sprintf("/v1/requests/%d/request", exp.RequestRow),
		fmt.Sprintf("/v1/requests/%d/response", exp.RequestRow),
	} {
		code, body := do(t, h, http.MethodGet, target, testKey, "")
		if code != http.StatusGatewayTimeout || !strings.Contains(body, `"error"`) {
			t.Errorf("%s past the deadline: %d %.200s, want 504 with an error", target, code, body)
		}
	}
}
