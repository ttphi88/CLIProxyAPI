package reqlogapi

import (
	"context"
	"path/filepath"
	"slices"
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
