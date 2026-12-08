// Command mockupstream is a fake OpenAI Responses upstream for scripts/custom-verify.sh.
// It answers every POST to .../responses with a short completed event stream, or with
// HTTP 400 when the body contains "verify-fail", and writes its port to the file named
// by -port-file once it listens. Used by: scripts/custom-verify.sh (smoke).
//
// Each base URL path prefix is one fake account: /a/v1/... is account "a", /v1/...
// is "default". POST /_mock/quota?account=a&used=85&reset_at=<unix> makes that
// account's responses carry Codex weekly quota headers; GET /_mock/requests
// returns how many upstream requests the mock has received.
//
// A body containing "verify-slow" is answered after 4 s. A body containing
// "verify-codex-shell" plays one Codex tool turn: without a function_call_output
// the answer calls the request's shell tool to run "sleep 5"; with one it ends
// the turn with codexDone. Used by: scripts/verify/codex-idle-e2e.sh.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	reply     = "Hello from the verify mock upstream."
	codexDone = "verify codex idle done"
	slowDelay = 4 * time.Second
)

var (
	mu       sync.Mutex
	quota    = map[string]http.Header{} // account -> quota headers its responses carry
	requests int
)

func main() {
	portFile := flag.String("port-file", "", "write the listening port to this file")
	flag.Parse()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	if *portFile != "" {
		port := ln.Addr().(*net.TCPAddr).Port
		if err := os.WriteFile(*portFile, []byte(fmt.Sprint(port)), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	log.Fatal(http.Serve(ln, http.HandlerFunc(handle)))
}

func handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/_mock/quota":
		setQuota(w, r)
		return
	case "/_mock/requests":
		mu.Lock()
		fmt.Fprint(w, requests)
		mu.Unlock()
		return
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"list","data":[{"id":"mock","object":"model"}]}`)
		return
	}
	body, _ := io.ReadAll(r.Body)
	mu.Lock()
	requests++
	for key, values := range quota[account(r.URL.Path)] {
		w.Header()[key] = values
	}
	mu.Unlock()
	if bytes.Contains(body, []byte("verify-fail")) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"mock upstream rejected the request","type":"invalid_request_error"}}`)
		return
	}
	if !strings.HasSuffix(r.URL.Path, "/responses") {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Model string `json:"model"`
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	json.Unmarshal(body, &req)
	if bytes.Contains(body, []byte("verify-slow")) {
		time.Sleep(slowDelay)
	}

	text := reply
	if bytes.Contains(body, []byte("verify-codex-shell")) {
		if !bytes.Contains(body, []byte("function_call_output")) {
			names := make([]string, 0, len(req.Tools))
			for _, tool := range req.Tools {
				names = append(names, tool.Name)
			}
			call, ok := shellCall(names)
			if !ok {
				log.Printf("verify-codex-shell: no shell tool in %v; body %s", names, body)
				http.Error(w, "mock: the request has no shell tool", http.StatusBadRequest)
				return
			}
			log.Printf("verify-codex-shell: calling %s", call["name"])
			streamItem(w, req.Model, call)
			return
		}
		log.Printf("verify-codex-shell: got the tool output, ending the turn")
		text = codexDone
	}
	streamItem(w, req.Model, map[string]any{"id": "msg_verify", "type": "message", "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}})
}

// shellCall is a function call that runs "sleep 5" with the first shell tool
// Codex offers; each tool takes its own argument shape.
func shellCall(tools []string) (map[string]any, bool) {
	args := map[string]any{
		"exec_command":  map[string]any{"cmd": "sleep 5"},
		"shell_command": map[string]any{"command": "sleep 5"},
		"shell":         map[string]any{"command": []string{"bash", "-lc", "sleep 5"}},
	}
	for _, name := range tools {
		if a, ok := args[name]; ok {
			data, _ := json.Marshal(a)
			return map[string]any{"id": "fc_verify", "type": "function_call", "status": "completed",
				"call_id": "call_verify_sleep", "name": name, "arguments": string(data)}, true
		}
	}
	return nil, false
}

// streamItem streams a completed response whose only output is item; a
// message item also gets its added and text delta events.
func streamItem(w http.ResponseWriter, model string, item map[string]any) {
	base := map[string]any{"id": "resp_verify", "object": "response", "model": model, "status": "in_progress", "output": []any{}}
	done := map[string]any{"id": "resp_verify", "object": "response", "model": model, "status": "completed",
		"output": []any{item}, "usage": map[string]any{"input_tokens": 12, "output_tokens": 7, "total_tokens": 19}}

	events := []map[string]any{{"type": "response.created", "response": base}}
	if item["type"] == "message" {
		text := item["content"].([]any)[0].(map[string]any)["text"]
		events = append(events,
			map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"id": item["id"], "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}},
			map[string]any{"type": "response.output_text.delta", "item_id": item["id"], "output_index": 0, "content_index": 0, "delta": text})
	}
	events = append(events,
		map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
		map[string]any{"type": "response.completed", "response": done})

	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range events {
		data, _ := json.Marshal(ev)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], data)
	}
}

// account is the first path segment, or "default" for paths that start at /v1.
func account(path string) string {
	first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if first == "" || first == "v1" {
		return "default"
	}
	return first
}

// setQuota stores the weekly Codex quota headers one account reports.
func setQuota(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	h := http.Header{}
	h.Set("X-Codex-Primary-Used-Percent", q.Get("used"))
	h.Set("X-Codex-Primary-Window-Minutes", "10080")
	h.Set("X-Codex-Primary-Reset-At", q.Get("reset_at"))
	mu.Lock()
	quota[q.Get("account")] = h
	mu.Unlock()
	io.WriteString(w, "ok")
}
