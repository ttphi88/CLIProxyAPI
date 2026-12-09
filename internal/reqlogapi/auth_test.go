package reqlogapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Wrong keys are slowed down across the whole server, not per request: n
// parallel guesses take at least n delays in total.
func TestWrongKeysWaitInTurn(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	defer func(d time.Duration) { wrongKeyDelay = d }(wrongKeyDelay)
	wrongKeyDelay = 20 * time.Millisecond
	const guesses = 10
	start := time.Now()
	var wg sync.WaitGroup
	codes := make([]int, guesses)
	for i := range guesses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = do(t, h, http.MethodPost, "/v1/query", "wrong-"+testKey, "SELECT 1")
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	for i, code := range codes {
		if code != http.StatusUnauthorized {
			t.Errorf("guess %d: %d, want 401", i, code)
		}
	}
	if want := guesses * wrongKeyDelay; elapsed < want {
		t.Fatalf("%d parallel wrong keys answered in %s, want at least %s (%s each, one at a time)", guesses, elapsed, want, wrongKeyDelay)
	}
}

// A request with the right key doesn't wait behind wrong-key guesses.
func TestRightKeyDoesntWaitForGuesses(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	wrongKeyTurn <- struct{}{} // as if guesses keep the delay busy
	defer func() { <-wrongKeyTurn }()
	done := make(chan int, 1)
	go func() {
		code, _ := do(t, h, http.MethodPost, "/v1/query", testKey, "SELECT 1")
		done <- code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("right key: %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a request with the right key waited for the wrong-key delay")
	}
}

// waitFor polls cond until it holds or 10 s pass.
func waitFor(cond func() bool) bool {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}

// A wrong-key request whose client leaves stops waiting, both for its turn
// and during its delay, and gives up its turn.
func TestWrongKeyLeavesWithItsClient(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	defer func(d time.Duration) { wrongKeyDelay = d }(wrongKeyDelay)
	wrongKeyDelay = time.Hour
	leave := func(name string, started func() bool) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := httptest.NewRequest(http.MethodPost, "/v1/query", strings.NewReader("SELECT 1")).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer wrong-"+testKey)
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(httptest.NewRecorder(), req)
		}()
		if !waitFor(started) {
			t.Fatalf("%s: the request never started waiting", name)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the request still waits 10 s after its client left", name)
		}
	}

	wrongKeyTurn <- struct{}{} // another guess has the turn
	leave("waiting for its turn", func() bool { return true })
	<-wrongKeyTurn

	leave("during its delay", func() bool { return len(wrongKeyTurn) == 1 })
	select {
	case wrongKeyTurn <- struct{}{}:
		<-wrongKeyTurn
	default:
		t.Fatal("a request that left during its delay still holds the turn")
	}
}

// Over real connections: wrong-key clients with and without a body leave
// while one guess has the delay and the rest wait for their turn. The server
// must hold none of their requests afterwards.
func TestWrongKeysReleasedWhenClientsLeave(t *testing.T) {
	srv, _ := newTestServer(t)
	defer func(d time.Duration) { wrongKeyDelay = d }(wrongKeyDelay)
	wrongKeyDelay = time.Hour
	var active atomic.Int64
	h := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer active.Add(-1)
		h.ServeHTTP(w, r)
	}))
	released := false
	defer func() {
		if released { // Close waits for every held request
			ts.Close()
		}
	}()
	const clients = 40
	ctx, cancel := context.WithCancel(context.Background())
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	var wg sync.WaitGroup
	for i := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/requests/1/response", nil)
			if i%2 == 0 {
				req, _ = http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/query", strings.NewReader("SELECT 1"))
			}
			req.Header.Set("Authorization", "Bearer wrong")
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
				t.Errorf("client %d got %d before it left", i, resp.StatusCode)
			}
		}()
	}
	if !waitFor(func() bool { return active.Load() == clients }) {
		cancel()
		t.Fatalf("%d of %d requests reached the server", active.Load(), clients)
	}
	cancel()
	wg.Wait()
	released = waitFor(func() bool { return active.Load() == 0 })
	if !released {
		t.Fatalf("the server still holds %d of %d requests 10 s after their clients left", active.Load(), clients)
	}
}
