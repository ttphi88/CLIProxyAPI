package reqlogapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"
	"time"
)

// wrongKeyDelay slows down guessing: a request with a wrong key waits this
// long before its 401, and wrong keys wait their turn across the whole server,
// so parallel guesses get no more than one answer per delay. There is no
// lockout, and a per-address ban wouldn't help: behind tailscale serve every
// client comes from 127.0.0.1. A variable so tests can shorten it.
var wrongKeyDelay = 250 * time.Millisecond

// wrongKeyTurn is held during one wrong key's delay. Requests with the right
// key never touch it.
var wrongKeyTurn sync.Mutex

// ManagementKey is CPA's management key, read from the compose secret file.
type ManagementKey struct{ secret []byte }

// String keeps the key out of logs and errors.
func (ManagementKey) String() string { return "[redacted]" }

// GoString keeps the key out of %#v.
func (ManagementKey) GoString() string { return "[redacted]" }

// Matches compares a bearer token with the key in constant time. An empty key
// matches nothing.
func (k ManagementKey) Matches(token string) bool {
	if len(k.secret) == 0 {
		return false
	}
	want, got := sha256.Sum256(k.secret), sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(want[:], got[:]) == 1
}

// requireKey answers 401 with an APIError unless the request carries the key
// as "Authorization: Bearer <key>".
func requireKey(k ManagementKey, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, sent := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !sent || !k.Matches(strings.TrimSpace(token)) {
			msg := "missing management key"
			if sent {
				msg = "wrong management key"
				wrongKeyTurn.Lock()
				time.Sleep(wrongKeyDelay)
				wrongKeyTurn.Unlock()
			}
			writeError(w, http.StatusUnauthorized, APIError{Error: msg,
				Hint: `Send the CPA management key on every /v1/ request: -H "Authorization: Bearer $CPA_MANAGEMENT_KEY".`})
			return
		}
		next.ServeHTTP(w, r)
	})
}
