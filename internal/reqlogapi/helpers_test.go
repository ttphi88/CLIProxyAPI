package reqlogapi

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogapi/fixture"
)

const testKey = "unit-test-management-key"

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
		Key:            ManagementKey{secret: []byte(testKey)},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, exp
}

// do sends a request through the server's handler; key "" sends none.
func do(t *testing.T, h http.Handler, method, target, key, body string) (int, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = bytes.NewBufferString(body)
	}
	req := httptest.NewRequest(method, target, r)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}
