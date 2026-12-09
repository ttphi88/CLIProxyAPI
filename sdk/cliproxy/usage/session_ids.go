package usage

import (
	"context"
	"strings"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coresession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

// SessionIDs returns a usage record's session and parent session as canonical
// UUIDs: the record's own, or else the client request metadata's. A record
// whose session equals the metadata's and that names no parent takes the
// metadata's parent. The parent is empty when there is no session or when it
// equals the session. The Redis usage queue and the request log's calls table
// both use it, so both report the same thread.
func SessionIDs(ctx context.Context, record Record) (session, parent string) {
	meta := internallogging.GetClientRequestMetadata(ctx)
	session = strings.TrimSpace(record.SessionID)
	parent = strings.TrimSpace(record.ParentSessionID)
	if session == "" {
		session = strings.TrimSpace(meta.SessionID)
		parent = strings.TrimSpace(meta.ParentSessionID)
	} else if parent == "" && session == strings.TrimSpace(meta.SessionID) {
		parent = strings.TrimSpace(meta.ParentSessionID)
	}
	session = coresession.NormalizeToCanonicalUUID(session)
	parent = coresession.NormalizeToCanonicalUUID(parent)
	if session == "" || session == parent {
		parent = ""
	}
	return session, parent
}
