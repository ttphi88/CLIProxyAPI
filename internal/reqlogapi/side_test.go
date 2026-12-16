package reqlogapi

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogapi/fixture"
)

// TestClaudeCodeSideRequests: the fixture's Claude Code thread holds a title
// call, prompt suggestions and a WebFetch summary under its session id. The
// messages and the thread's previews show only the real turns, with the first
// prompt; the turns list every call and marks the side requests; and a page
// that starts right after a side request compares with the last real turn.
func TestClaudeCodeSideRequests(t *testing.T) {
	srv, exp := newTestServer(t)
	checkMessagesThread(t, srv.Handler(), exp.ClaudeCode)
}

// TestSideRequestsOnlyFromClaudeCode: a tool-less Messages thread from another
// client (curl) has no side requests: it keeps its messages, its previews and
// each turn's new input.
func TestSideRequestsOnlyFromClaudeCode(t *testing.T) {
	srv, exp := newTestServer(t)
	checkMessagesThread(t, srv.Handler(), exp.PlainMessages)
}

// checkMessagesThread compares a fixture thread's messages, previews, side
// turns and one-turn pages with its expected answers.
func checkMessagesThread(t *testing.T, h http.Handler, cc fixture.CCExpect) {
	t.Helper()
	base := "/v1/threads/" + cc.Session

	var msgs MessagesPage
	getJSON(t, h, base+"/messages", &msgs)
	var got, want []string
	for _, m := range msgs.Messages {
		got = append(got, string(m.Role)+": "+m.Text)
	}
	for _, m := range cc.Messages {
		want = append(want, m.Role+": "+m.Text)
	}
	if !slices.Equal(got, want) {
		t.Errorf("messages:\n%q\nwant:\n%q", got, want)
	}

	from := time.Now().Add(-15 * 24 * time.Hour).UTC().Format(time.RFC3339)
	to := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	var threads ThreadsPage
	getJSON(t, h, "/v1/threads?limit=100&from="+url.QueryEscape(from)+"&to="+url.QueryEscape(to), &threads)
	var row *ThreadRow
	for i := range threads.Threads {
		if string(threads.Threads[i].Session) == cc.Session {
			row = &threads.Threads[i]
		}
	}
	switch {
	case row == nil:
		t.Errorf("thread %s is not listed", cc.Session)
	case row.FirstPrompt == nil || *row.FirstPrompt != cc.FirstPrompt:
		t.Errorf("first_prompt %v, want %q", deref(row.FirstPrompt), cc.FirstPrompt)
	}
	if row != nil && (row.LastReply == nil || *row.LastReply != cc.LastReply) {
		t.Errorf("last_reply %v, want %q", deref(row.LastReply), cc.LastReply)
	}

	// Decoded here, not into Turn, so the test reads the JSON a client gets.
	type turnJSON struct {
		N        int    `json:"n"`
		Side     bool   `json:"side"`
		NewInput []Item `json:"new_input"`
	}
	var all struct {
		Total int        `json:"total_turns"`
		Turns []turnJSON `json:"turns"`
	}
	getJSON(t, h, base+"/turns?limit=100", &all)
	var side []int
	for _, tn := range all.Turns {
		if tn.Side {
			side = append(side, tn.N)
		}
	}
	if all.Total != cc.Calls || len(all.Turns) != cc.Calls || !slices.Equal(side, cc.Side) {
		t.Errorf("turns: total %d, %d listed, side %v; want %d, side %v", all.Total, len(all.Turns), side, cc.Calls, cc.Side)
	}

	for _, p := range cc.Pages {
		var page struct {
			Turns []turnJSON `json:"turns"`
		}
		getJSON(t, h, fmt.Sprintf("%s/turns?from=%d&limit=1", base, p.From), &page)
		var wantItems []Item
		for _, it := range p.NewInput {
			wantItems = append(wantItems, Item{Kind: ItemKind(it.Kind), Name: it.Name, Text: it.Text, Truncated: it.Truncated})
		}
		if len(page.Turns) != 1 || !slices.Equal(page.Turns[0].NewInput, wantItems) {
			t.Errorf("from=%d: new input\n got %+v\nwant %+v", p.From, page.Turns, wantItems)
		}
	}
}

func deref(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}
