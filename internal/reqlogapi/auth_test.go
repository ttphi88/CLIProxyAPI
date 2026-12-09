package reqlogapi

import (
	"net/http"
	"sync"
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
	wrongKeyTurn.Lock() // as if guesses keep the delay busy
	defer wrongKeyTurn.Unlock()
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
