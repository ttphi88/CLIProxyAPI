package reqlogapi

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strings"

	log "github.com/sirupsen/logrus"
)

// CallerKeys are the API's callers, read from REQLOG_API_KEYS_FILE: one
// "<name> <sha256 hex of the key>" per line, with blank lines and # comments
// skipped. The file holds no key, only its hash, so a copy of it gives nobody
// access.
type CallerKeys struct {
	names  []string
	hashes [][]byte // sha256 of each key, same order as names
}

// LoadCallerKeys reads a keys file. A missing, empty or malformed file is an
// error, so the API never starts open by accident.
func LoadCallerKeys(path string) (CallerKeys, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return CallerKeys{}, fmt.Errorf("REQLOG_API_KEYS_FILE: %w", err)
	}
	return parseCallerKeys(data)
}

func parseCallerKeys(data []byte) (CallerKeys, error) {
	var k CallerKeys
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return CallerKeys{}, fmt.Errorf("REQLOG_API_KEYS_FILE line %d: want \"<name> <sha256 hex of the key>\"", n)
		}
		sum, err := hex.DecodeString(fields[1])
		if err != nil || len(sum) != sha256.Size {
			return CallerKeys{}, fmt.Errorf("REQLOG_API_KEYS_FILE line %d: %q is not a sha256 hex digest", n, fields[1])
		}
		if seen[fields[0]] || seen[fields[1]] {
			return CallerKeys{}, fmt.Errorf("REQLOG_API_KEYS_FILE line %d: the name or hash is listed twice", n)
		}
		seen[fields[0]], seen[fields[1]] = true, true
		k.names = append(k.names, fields[0])
		k.hashes = append(k.hashes, sum)
	}
	if err := sc.Err(); err != nil {
		return CallerKeys{}, fmt.Errorf("REQLOG_API_KEYS_FILE: %w", err)
	}
	if len(k.names) == 0 {
		return CallerKeys{}, fmt.Errorf("REQLOG_API_KEYS_FILE lists no key")
	}
	return k, nil
}

// caller returns the name whose key hashes to the same sha256 as key, or
// false. It compares with every entry in constant time.
func (k CallerKeys) caller(key string) (string, bool) {
	sum := sha256.Sum256([]byte(key))
	name, found := "", false
	for i, h := range k.hashes {
		if subtle.ConstantTimeCompare(sum[:], h) == 1 {
			name, found = k.names[i], true
		}
	}
	return name, found
}

// requireKey lets a request through only with "Authorization: Bearer <key>"
// of a listed caller, and logs the caller's name with each request.
func requireKey(keys CallerKeys, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		name, known := keys.caller(strings.TrimSpace(key))
		if !ok || !known {
			writeError(w, http.StatusUnauthorized, APIError{
				Error: "missing or unknown API key",
				Hint:  `Send your key as "Authorization: Bearer $CPA_LOG_KEY". Ask the operator for a key if you have none.`,
			})
			return
		}
		log.Infof("reqlog-api: %s %s %s", name, r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}
