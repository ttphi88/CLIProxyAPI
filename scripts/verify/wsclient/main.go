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
// and runs one more turn to show the socket still works; with -expect none, it
// closes the socket with code 1000 right after the last turn.
//
// -frames DIR saves each frame it sends as DIR/turn-N.json, and each frame it
// receives during a turn as a line of DIR/received.jsonl. With -fail-turn N,
// turn N's user text is "verify-fail", which the mock upstream answers with
// HTTP 400; that turn passes on an error event and fails on response.completed.
// -error-turn N expects the same of turn N without asking the mock to fail,
// for a turn the proxy itself refuses.
package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
	expect := flag.String("expect", "close", "close, open or none")
	frames := flag.String("frames", "", "save each sent frame as turn-N.json in this folder")
	failTurn := flag.Int("fail-turn", 0, "this turn asks the mock upstream for a 400 and expects an error event")
	errorTurn := flag.Int("error-turn", 0, "this turn expects an error event from the proxy")
	minWait := flag.Duration("min", 0, "with -expect close: earliest accepted close after the last turn")
	maxWait := flag.Duration("max", 0, "with -expect close: latest accepted close after the last turn")
	silent := flag.Duration("silent", 0, "with -expect open: how long to stay silent")
	flag.Parse()
	c := client{model: *model, input: *input, framesDir: *frames, failTurn: *failTurn, errorTurn: *errorTurn}
	if err := c.run(*url, *key, *turns, *every, *minTurn, *expect, *minWait, *maxWait, *silent); err != nil {
		fmt.Println("FAIL:", err)
		os.Exit(1)
	}
	fmt.Println("OK")
}

// client holds what every turn needs.
type client struct {
	model, input, framesDir string
	failTurn, errorTurn     int
	conn                    *websocket.Conn
	frames                  chan frame
}

func (c *client) run(url, key string, turns int, every, minTurn time.Duration, expect string, minWait, maxWait, silent time.Duration) error {
	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": {"Bearer " + key}})
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()
	frames := make(chan frame, 64)
	c.conn, c.frames = conn, frames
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
		if err := c.turn(i); err != nil {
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
		if err := c.turn(turns + 1); err != nil {
			return fmt.Errorf("after the silence: %w", err)
		}
		fmt.Println("a turn after the silence completed")
	case "none":
		msg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done")
		if err := conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second)); err != nil {
			// The proxy ends the socket itself after an error event.
			fmt.Printf("the socket was already closed: %v\n", err)
		} else {
			fmt.Println("closed the socket after the last turn")
		}
	default:
		return fmt.Errorf("unknown -expect %q", expect)
	}
	return nil
}

// turn sends one response.create and reads until response.completed; a close
// or error event fails it. The -fail-turn turn is the reverse: it needs an
// error event, and response.completed fails it.
func (c *client) turn(n int) error {
	text, wantError := fmt.Sprintf("%s %d", c.input, n), n == c.failTurn || n == c.errorTurn
	if n == c.failTurn {
		text = fmt.Sprintf("verify-fail %d", n)
	}
	doc := ojson.NewDocString(`{"type":"response.create","input":[{"type":"message","role":"user","content":[{"type":"input_text"}]}]}`)
	if err := doc.Set("model", c.model); err != nil {
		return err
	}
	if err := doc.Set("input.0.content.0.text", text); err != nil {
		return err
	}
	payload := doc.Bytes()
	if c.framesDir != "" {
		if err := os.WriteFile(filepath.Join(c.framesDir, fmt.Sprintf("turn-%d.json", n)), payload, 0o644); err != nil {
			return fmt.Errorf("turn %d: save frame: %w", n, err)
		}
	}
	conn, frames := c.conn, c.frames
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		return fmt.Errorf("turn %d: write: %w", n, err)
	}
	timeout := time.After(30 * time.Second)
	for {
		select {
		case f := <-frames:
			if f.err != nil {
				return fmt.Errorf("turn %d: read: %w", n, f.err)
			}
			if err := c.saveReceived(f.payload); err != nil {
				return fmt.Errorf("turn %d: %w", n, err)
			}
			switch ojson.GetBytesNoCopy(f.payload, "type").String() {
			case "response.completed":
				if wantError {
					return fmt.Errorf("turn %d: response.completed, want an error event", n)
				}
				return nil
			case "error":
				if wantError {
					fmt.Printf("turn %d got the error event it asked for: %s\n", n, f.payload)
					return nil
				}
				return fmt.Errorf("turn %d: error event %s", n, f.payload)
			}
		case <-timeout:
			return fmt.Errorf("turn %d: no response.completed within 30s", n)
		}
	}
}

// saveReceived appends a received frame to -frames DIR/received.jsonl.
func (c *client) saveReceived(payload []byte) error {
	if c.framesDir == "" {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(c.framesDir, "received.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("save received frame: %w", err)
	}
	_, err = f.Write(append(append([]byte(nil), payload...), '\n'))
	return errors.Join(err, f.Close())
}

func since(t time.Time) time.Duration { return time.Since(t).Round(time.Millisecond) }
