package reqlogapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogapi/fixture"
)

// newTestServer serves a fresh fixture written around now.
func newTestServer(t *testing.T) (*Server, *fixture.Expected) {
	t.Helper()
	dir := t.TempDir()
	exp, err := fixture.Write(fixture.Options{Dir: dir, Anchor: time.Now(), Location: time.Local})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		BaseURL:        "http://reqlog.test",
		RequestLogPath: filepath.Join(dir, fixture.RequestLogFile),
		UsagePath:      filepath.Join(dir, fixture.UsageFile),
		KeysPath:       writeTestKeys(t, dir),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, exp
}

// do sends a request through the server's handler.
func do(t *testing.T, h http.Handler, method, target, body string) (int, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = bytes.NewBufferString(body)
	}
	req := httptest.NewRequest(method, target, r)
	req.Header.Set("Authorization", "Bearer "+testKey)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// testKey is the key of caller "test" in every test server's keys file.
const testKey = "test-key-for-reqlog-api"

// writeTestKeys writes a keys file with the callers "test" (testKey) and
// "other" into dir and returns its path.
func writeTestKeys(t *testing.T, dir string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(testKey))
	other := sha256.Sum256([]byte("other-key"))
	path := filepath.Join(dir, "reqlog-api-keys")
	data := "# callers\ntest " + hex.EncodeToString(sum[:]) + "\nother " + hex.EncodeToString(other[:]) + "\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
