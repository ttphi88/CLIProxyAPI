package reqlogapi

import (
	"bytes"
	"sort"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
)

// format reads one wire format's content: the input items that a request
// body's new parts hold, and the output items that a stored response holds.
// A row that matches no format gets no items and a gap of kind unknown.
type format struct {
	name string
	// matches reports whether a request row (method, URL) uses this format.
	matches func(method, url string) bool
	// newInput picks the parts of cur that prev, the last real turn before it
	// (side requests skipped), didn't send: by position (parts past prev's
	// count), not by hash, because Claude Code moves cache_control markers on
	// old messages. A shorter history (compaction) keeps only the last part; a
	// Responses frame with previous_response_id is new as a whole.
	newInput func(prev, cur []reqlogdb.StoredPart) []reqlogdb.StoredPart
	// input reads one new part: key is the body key it came from.
	input func(key string, data []byte) ([]Item, error)
	// output reads a stored response: an SSE stream, a JSON body, or a
	// WebSocket turn's events.
	output func(response []byte) ([]Item, error)
}

var formats = []format{
	anthropicMessages, // POST /v1/messages (Claude Code)
	openAIResponses,   // POST /v1/responses, /backend-api/codex/responses (SSE)
	openAIResponsesWS, // WS rows: a response.create frame and its events
	openAIChat,        // POST /v1/chat/completions
}

var (
	anthropicMessages = format{
		name:     "anthropic-messages",
		matches:  route("POST", "/messages"),
		newInput: byPosition("messages"),
		input:    partItems("messages", anthropicMessage),
		output:   anthropicOutput,
	}
	openAIResponses = format{
		name:     "openai-responses",
		matches:  route("POST", "/responses"),
		newInput: byPosition("input"),
		input:    partItems("input", responsesItem),
		output:   responsesOutput,
	}
	openAIResponsesWS = format{
		name:     "openai-responses-ws",
		matches:  route("WS", "/responses"),
		newInput: incrementalOrByPosition("input"),
		input:    partItems("input", responsesItem),
		output:   websocketOutput,
	}
	openAIChat = format{
		name:     "openai-chat",
		matches:  route("POST", "/chat/completions"),
		newInput: byPosition("messages"),
		input:    partItems("messages", chatMessage),
		output:   chatOutput,
	}
)

// formatFor returns the row's format, or false when none matches.
func formatFor(method, url string) (format, bool) {
	for _, f := range formats {
		if f.matches(method, url) {
			return f, true
		}
	}
	return format{}, false
}

// gapKind judges the gap before a turn from its new input: the first item the
// client side added decides. Echoed assistant items are skipped.
func gapKind(newInput []Item) GapKind {
	for _, it := range newInput {
		switch it.Kind {
		case ItemToolResult:
			return GapTool
		case ItemUserText:
			return GapUser
		}
	}
	return GapUnknown
}

func route(method, suffix string) func(string, string) bool {
	return func(m, url string) bool {
		path, _, _ := strings.Cut(url, "?")
		return m == method && strings.HasSuffix(path, suffix)
	}
}

func partsOf(parts []reqlogdb.StoredPart, key string) []reqlogdb.StoredPart {
	var out []reqlogdb.StoredPart
	for _, p := range parts {
		if p.Key == key {
			out = append(out, p)
		}
	}
	return out
}

// byPosition is new input for clients that resend the whole history: the
// parts under key past the previous turn's count. With no previous turn every
// part is new; with a history no longer than before only the last part is.
func byPosition(key string) func(prev, cur []reqlogdb.StoredPart) []reqlogdb.StoredPart {
	return func(prev, cur []reqlogdb.StoredPart) []reqlogdb.StoredPart {
		c, p := partsOf(cur, key), len(partsOf(prev, key))
		switch {
		case p == 0:
			return c
		case len(c) > p:
			return c[p:]
		case len(c) > 0:
			return c[len(c)-1:]
		}
		return nil
	}
}

// incrementalOrByPosition is new input for Responses WebSocket frames. A frame
// with previous_response_id sends only the new items, so its first item
// differs from the previous frame's and all of it is new; a frame that
// resends the history starts like the previous one and is read by position.
func incrementalOrByPosition(key string) func(prev, cur []reqlogdb.StoredPart) []reqlogdb.StoredPart {
	positional := byPosition(key)
	return func(prev, cur []reqlogdb.StoredPart) []reqlogdb.StoredPart {
		c, p := partsOf(cur, key), partsOf(prev, key)
		if len(p) > 0 && len(c) > 0 && c[0].Hash != p[0].Hash {
			return c
		}
		return positional(prev, cur)
	}
}

// partItems reads parts under key with one item reader; other keys hold no
// conversation items.
func partItems(key string, read func(ojson.Result) []Item) func(string, []byte) ([]Item, error) {
	return func(k string, data []byte) ([]Item, error) {
		if k != key || !ojson.ValidBytes(data) {
			return nil, nil
		}
		return read(ojson.ParseBytes(data)), nil
	}
}

func textKind(role string) ItemKind {
	switch role {
	case "assistant":
		return ItemAssistantText
	case "system", "developer":
		return ItemContext
	}
	return ItemUserText
}

// contentText joins the text of a content value: a string, or an array of
// blocks with text; other blocks show as [type].
func contentText(v ojson.Result) string {
	if v.Type == ojson.String {
		return v.String()
	}
	if !v.IsArray() {
		return v.Raw
	}
	var parts []string
	for _, b := range v.Array() {
		if t := b.Get("text"); t.Exists() {
			parts = append(parts, t.String())
		} else if b.Type == ojson.String {
			parts = append(parts, b.String())
		} else {
			parts = append(parts, "["+b.Get("type").String()+"]")
		}
	}
	return strings.Join(parts, "\n")
}

// anthropicMessage reads one Messages API message.
func anthropicMessage(m ojson.Result) []Item {
	role := m.Get("role").String()
	content := m.Get("content")
	if !content.IsArray() {
		return []Item{{Kind: textKind(role), Text: content.String()}}
	}
	var items []Item
	for _, b := range content.Array() {
		items = append(items, anthropicBlock(role, b))
	}
	return items
}

func anthropicBlock(role string, b ojson.Result) Item {
	switch typ := b.Get("type").String(); typ {
	case "text":
		return Item{Kind: textKind(role), Text: b.Get("text").String()}
	case "tool_use", "server_tool_use":
		return Item{Kind: ItemToolCall, Name: b.Get("name").String(), Text: b.Get("input").Raw}
	case "tool_result":
		return Item{Kind: ItemToolResult, Text: contentText(b.Get("content"))}
	case "thinking":
		return Item{Kind: ItemReasoning, Text: b.Get("thinking").String()}
	case "redacted_thinking":
		return Item{Kind: ItemReasoning}
	default:
		return Item{Kind: ItemOther, Name: typ}
	}
}

// anthropicOutput reads a Messages response: a JSON message, or the SSE
// stream's content blocks in index order.
func anthropicOutput(response []byte) ([]Item, error) {
	if body := bytes.TrimSpace(response); len(body) > 0 && body[0] == '{' {
		return anthropicMessage(ojson.ParseBytes(body)), nil
	}
	type block struct {
		item  Item
		input strings.Builder
	}
	blocks := map[int64]*block{}
	for _, ev := range sseEvents(response) {
		idx := ev.Get("index").Int()
		switch ev.Get("type").String() {
		case "content_block_start":
			cb := ev.Get("content_block")
			b := &block{item: anthropicBlock("assistant", cb)}
			if b.item.Kind == ItemToolCall {
				b.item.Text = ""
			}
			blocks[idx] = b
		case "content_block_delta":
			b := blocks[idx]
			if b == nil {
				continue
			}
			d := ev.Get("delta")
			switch d.Get("type").String() {
			case "text_delta":
				b.item.Text += d.Get("text").String()
			case "thinking_delta":
				b.item.Text += d.Get("thinking").String()
			case "input_json_delta":
				b.input.WriteString(d.Get("partial_json").String())
			}
		}
	}
	keys := make([]int64, 0, len(blocks))
	for k := range blocks {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	items := make([]Item, 0, len(keys))
	for _, k := range keys {
		b := blocks[k]
		if b.item.Kind == ItemToolCall {
			b.item.Text = b.input.String()
		}
		items = append(items, b.item)
	}
	return items, nil
}

// responsesItem reads one Responses API input or output item.
func responsesItem(it ojson.Result) []Item {
	if it.Type == ojson.String {
		return []Item{{Kind: ItemUserText, Text: it.String()}}
	}
	switch typ := it.Get("type").String(); typ {
	case "", "message":
		role := it.Get("role").String()
		content := it.Get("content")
		if !content.IsArray() {
			return []Item{{Kind: textKind(role), Text: content.String()}}
		}
		var items []Item
		for _, c := range content.Array() {
			switch ct := c.Get("type").String(); ct {
			case "input_text", "output_text", "text":
				items = append(items, Item{Kind: textKind(role), Text: c.Get("text").String()})
			case "refusal":
				items = append(items, Item{Kind: ItemAssistantText, Text: c.Get("refusal").String()})
			default:
				items = append(items, Item{Kind: ItemOther, Name: ct})
			}
		}
		return items
	case "function_call":
		return []Item{{Kind: ItemToolCall, Name: it.Get("name").String(), Text: it.Get("arguments").String()}}
	case "custom_tool_call":
		return []Item{{Kind: ItemToolCall, Name: it.Get("name").String(), Text: it.Get("input").String()}}
	case "function_call_output", "custom_tool_call_output":
		return []Item{{Kind: ItemToolResult, Text: contentText(it.Get("output"))}}
	case "reasoning":
		return []Item{{Kind: ItemReasoning, Text: contentText(it.Get("summary"))}}
	default:
		return []Item{{Kind: ItemOther, Name: typ}}
	}
}

// responsesOutput reads a Responses response: a JSON response object, or the
// SSE stream's events.
func responsesOutput(response []byte) ([]Item, error) {
	if body := bytes.TrimSpace(response); len(body) > 0 && body[0] == '{' {
		return responseObjectItems(ojson.ParseBytes(body)), nil
	}
	return responsesEventItems(sseEvents(response)), nil
}

// websocketOutput reads a WebSocket turn's stored events (see
// cmd/reqlog/README.md, "WebSocket turns"): each a Timestamp line, an Event
// line and the payload.
func websocketOutput(response []byte) ([]Item, error) {
	var events []ojson.Result
	for _, block := range bytes.Split(response, []byte("\n\nTimestamp: ")) {
		_, rest, ok := bytes.Cut(block, []byte("\n"))
		if !ok {
			continue
		}
		kind, payload, ok := bytes.Cut(rest, []byte("\n"))
		if !ok || string(kind) != "Event: websocket.response" {
			continue
		}
		if payload = bytes.TrimSpace(payload); ojson.ValidBytes(payload) {
			events = append(events, ojson.ParseBytes(payload))
		}
	}
	return responsesEventItems(events), nil
}

func responseObjectItems(resp ojson.Result) []Item {
	var items []Item
	for _, it := range resp.Get("output").Array() {
		items = append(items, responsesItem(it)...)
	}
	return items
}

// responsesEventItems takes the completed response's output, or else the
// items the stream finished before it ended.
func responsesEventItems(events []ojson.Result) []Item {
	var done []Item
	for _, ev := range events {
		switch ev.Get("type").String() {
		case "response.completed", "response.done", "response.incomplete", "response.failed":
			if out := ev.Get("response.output"); out.IsArray() && len(out.Array()) > 0 {
				return responseObjectItems(ev.Get("response"))
			}
		case "response.output_item.done":
			done = append(done, responsesItem(ev.Get("item"))...)
		}
	}
	return done
}

// chatMessage reads one Chat Completions message.
func chatMessage(m ojson.Result) []Item {
	role := m.Get("role").String()
	content := m.Get("content")
	var items []Item
	switch role {
	case "tool":
		return []Item{{Kind: ItemToolResult, Text: contentText(content)}}
	case "system", "developer":
		return []Item{{Kind: ItemOther, Name: role, Text: contentText(content)}}
	}
	if content.Exists() && content.Type != ojson.Null {
		items = append(items, Item{Kind: textKind(role), Text: contentText(content)})
	}
	for _, tc := range m.Get("tool_calls").Array() {
		items = append(items, Item{Kind: ItemToolCall, Name: tc.Get("function.name").String(), Text: tc.Get("function.arguments").String()})
	}
	return items
}

// chatOutput reads a Chat Completions response: a JSON body, or the SSE
// stream's deltas joined.
func chatOutput(response []byte) ([]Item, error) {
	if body := bytes.TrimSpace(response); len(body) > 0 && body[0] == '{' {
		return chatMessage(ojson.ParseBytes(body).Get("choices.0.message")), nil
	}
	var text strings.Builder
	type call struct{ name, args strings.Builder }
	calls := map[int64]*call{}
	var order []int64
	for _, ev := range sseEvents(response) {
		d := ev.Get("choices.0.delta")
		text.WriteString(d.Get("content").String())
		for _, tc := range d.Get("tool_calls").Array() {
			i := tc.Get("index").Int()
			c := calls[i]
			if c == nil {
				c = &call{}
				calls[i] = c
				order = append(order, i)
			}
			c.name.WriteString(tc.Get("function.name").String())
			c.args.WriteString(tc.Get("function.arguments").String())
		}
	}
	var items []Item
	if text.Len() > 0 {
		items = append(items, Item{Kind: ItemAssistantText, Text: text.String()})
	}
	for _, i := range order {
		items = append(items, Item{Kind: ItemToolCall, Name: calls[i].name.String(), Text: calls[i].args.String()})
	}
	return items, nil
}

// sseEvents returns the JSON payloads of an SSE stream's data lines.
func sseEvents(stream []byte) []ojson.Result {
	var events []ojson.Result
	for _, line := range bytes.Split(stream, []byte("\n")) {
		data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:"))
		if !ok {
			continue
		}
		if data = bytes.TrimSpace(data); ojson.ValidBytes(data) {
			events = append(events, ojson.ParseBytes(data))
		}
	}
	return events
}
