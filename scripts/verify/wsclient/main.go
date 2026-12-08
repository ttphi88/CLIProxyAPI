// Command wsclient drives CPA's Responses WebSocket (GET /v1/responses) for
// scripts/custom-verify.sh: it runs turns and then checks whether the proxy
// closes the silent socket. It prints what it saw with timings and exits 0
// when the expectation holds, 1 otherwise.
//
//	wsclient -url ws://127.0.0.1:PORT/v1/responses -key K -model M [flags]
//
// It runs -turns turns, one starting every -every, each with -input in the
// user text; a close or error event during a turn, or a turn faster than
// -min-turn, fails it. Then, with
// -expect close, it waits for a close frame with code 1000 and reason
// "idle timeout" between -min (less 50 ms) and -max after the last turn ended; with
// -expect open, it stays silent for -silent, fails on any close or message,
// and runs one more turn to show the socket still works.
package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
)

// closeTolerance absorbs the gap between the server restarting its timer after
// a turn and this client reading response.completed, as the unit tests do.
const closeTolerance = 50 * time.Millisecond

// frame is one read from the socket: a message, or the error that ended it.
type frame struct {
	payload []byte
	err     error
}

func main() {
	url := flag.String("url", "", "WebSocket URL of /v1/responses")
	key := flag.String("key", "", "client API key")
	model := flag.String("model", "", "model name")
	turns := flag.Int("turns", 1, "number of turns")
	every := flag.Duration("every", time.Second, "interval between turn starts")
	input := flag.String("input", "wsclient turn", "user text of each turn")
	minTurn := flag.Duration("min-turn", 0, "shortest accepted turn, to prove an upstream delay")
	expect := flag.String("expect", "close", "close or open")
	minWait := flag.Duration("min", 0, "with -expect close: earliest accepted close after the last turn")
	maxWait := flag.Duration("max", 0, "with -expect close: latest accepted close after the last turn")
	silent := flag.Duration("silent", 0, "with -expect open: how long to stay silent")
	flag.Parse()
	if err := run(*url, *key, *model, *turns, *every, *input, *minTurn, *expect, *minWait, *maxWait, *silent); err != nil {
		fmt.Println("FAIL:", err)
		os.Exit(1)
	}
	fmt.Println("OK")
}

func run(url, key, model string, turns int, every time.Duration, input string, minTurn time.Duration, expect string, minWait, maxWait, silent time.Duration) error {
	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": {"Bearer " + key}})
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()
	frames := make(chan frame, 64)
	go func() {
		for {
			_, payload, err := conn.ReadMessage()
			frames <- frame{payload: payload, err: err}
			if err != nil {
				return
			}
		}
	}()

	start := time.Now()
	var lastEnd time.Time
	for i := 1; i <= turns; i++ {
		time.Sleep(time.Until(start.Add(time.Duration(i-1) * every)))
		began := time.Now()
		if err := turn(conn, frames, model, input, i); err != nil {
			return err
		}
		lastEnd = time.Now()
		fmt.Printf("turn %d completed at %s, took %s\n", i, since(start), since(began))
		if took := lastEnd.Sub(began); took < minTurn {
			return fmt.Errorf("turn %d took %s, want at least %s", i, took, minTurn)
		}
	}

	switch expect {
	case "close":
		select {
		case f := <-frames:
			after := since(lastEnd)
			if f.err == nil {
				return fmt.Errorf("message while idle after %s: %s", after, f.payload)
			}
			var closeErr *websocket.CloseError
			if !errors.As(f.err, &closeErr) {
				return fmt.Errorf("socket ended without a close frame %s after the last turn: %w", after, f.err)
			}
			fmt.Printf("close %d %q %s after the last turn\n", closeErr.Code, closeErr.Text, after)
			if closeErr.Code != websocket.CloseNormalClosure || closeErr.Text != "idle timeout" {
				return fmt.Errorf("close is %d %q, want 1000 \"idle timeout\"", closeErr.Code, closeErr.Text)
			}
			if after < minWait-closeTolerance || after > maxWait {
				return fmt.Errorf("close came %s after the last turn, want between %s and %s", after, minWait, maxWait)
			}
		case <-time.After(maxWait + 5*time.Second):
			return fmt.Errorf("no close within %s after the last turn", maxWait+5*time.Second)
		}
	case "open":
		select {
		case f := <-frames:
			return fmt.Errorf("socket not silent %s after the last turn: message %q, error %v", since(lastEnd), f.payload, f.err)
		case <-time.After(silent):
		}
		fmt.Printf("silent for %s with no close\n", silent)
		if err := turn(conn, frames, model, input, turns+1); err != nil {
			return fmt.Errorf("after the silence: %w", err)
		}
		fmt.Println("a turn after the silence completed")
	default:
		return fmt.Errorf("unknown -expect %q", expect)
	}
	return nil
}

// turn sends one response.create and reads until response.completed; a close
// or error event fails it.
func turn(conn *websocket.Conn, frames <-chan frame, model, input string, n int) error {
	doc := ojson.NewDocString(`{"type":"response.create","input":[{"type":"message","role":"user","content":[{"type":"input_text"}]}]}`)
	if err := doc.Set("model", model); err != nil {
		return err
	}
	if err := doc.Set("input.0.content.0.text", fmt.Sprintf("%s %d", input, n)); err != nil {
		return err
	}
	if err := conn.WriteMessage(websocket.TextMessage, doc.Bytes()); err != nil {
		return fmt.Errorf("turn %d: write: %w", n, err)
	}
	timeout := time.After(30 * time.Second)
	for {
		select {
		case f := <-frames:
			if f.err != nil {
				return fmt.Errorf("turn %d: read: %w", n, f.err)
			}
			switch ojson.GetBytesNoCopy(f.payload, "type").String() {
			case "response.completed":
				return nil
			case "error":
				return fmt.Errorf("turn %d: error event %s", n, f.payload)
			}
		case <-timeout:
			return fmt.Errorf("turn %d: no response.completed within 30s", n)
		}
	}
}

func since(t time.Time) time.Duration { return time.Since(t).Round(time.Millisecond) }
