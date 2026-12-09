package usage

import (
	"context"
	"net/http"
	"testing"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coresession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

// sessionCase is one way a usage record meets its thread: through the
// session headers the handler turned into request metadata, or through the
// record's own fields. The want values are the Redis feed's answers at the
// commit before SessionIDs existed (internal/redisqueue keeps the same table).
type sessionCase struct {
	name                    string
	headers                 http.Header
	record                  Record
	wantSession, wantParent string
}

func sessionCases() []sessionCase {
	return []sessionCase{
		{
			name:        "Claude Code session header",
			headers:     http.Header{"X-Claude-Code-Session-Id": {"3F2B6C1E-9A4D-4E7B-8C21-5D0F6A7B8C9D"}},
			wantSession: "3f2b6c1e-9a4d-4e7b-8c21-5d0f6a7b8c9d",
		},
		{
			name: "Codex session with a parent thread",
			headers: http.Header{
				"Session_id":               {"0199a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b"},
				"X-Codex-Parent-Thread-Id": {"0199a1b2-0000-7e5f-8a6b-7c8d9e0f1a2b"},
			},
			wantSession: "0199a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b",
			wantParent:  "0199a1b2-0000-7e5f-8a6b-7c8d9e0f1a2b",
		},
		{
			name:        "record carries its own session, unrelated to the header's",
			headers:     http.Header{"X-Claude-Code-Session-Id": {"3f2b6c1e-9a4d-4e7b-8c21-5d0f6a7b8c9d"}},
			record:      Record{SessionID: "codex:01a07e72-c84d-7fd3-8207-d217b41cc649"},
			wantSession: "01a07e72-c84d-7fd3-8207-d217b41cc649",
		},
		{
			name: "record carries the header's session and no parent: the header's parent fills in",
			headers: http.Header{
				"Session_id":               {"0199a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b"},
				"X-Codex-Parent-Thread-Id": {"0199a1b2-0000-7e5f-8a6b-7c8d9e0f1a2b"},
			},
			record:      Record{SessionID: "codex:0199a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b"},
			wantSession: "0199a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b",
			wantParent:  "0199a1b2-0000-7e5f-8a6b-7c8d9e0f1a2b",
		},
		{
			name: "no session anywhere",
		},
	}
}

// sessionContext builds the context a handler gives the usage record: the
// session headers become client request metadata, as in
// sdk/api/handlers.EnrichContextWithSessionHierarchy.
func sessionContext(headers http.Header) context.Context {
	ctx := context.Background()
	if info, ok := coresession.ExtractSessionInfo(headers, nil, nil); ok {
		ctx = internallogging.WithClientRequestMetadata(ctx, internallogging.ClientRequestMetadata{
			SessionID:       info.SessionID,
			ParentSessionID: info.ParentSessionID,
		})
	}
	return ctx
}

func TestSessionIDs(t *testing.T) {
	for _, c := range sessionCases() {
		t.Run(c.name, func(t *testing.T) {
			session, parent := SessionIDs(sessionContext(c.headers), c.record)
			if session != c.wantSession || parent != c.wantParent {
				t.Fatalf("SessionIDs = (%q, %q), want (%q, %q)", session, parent, c.wantSession, c.wantParent)
			}
		})
	}
}
