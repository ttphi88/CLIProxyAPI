// Command mockupstream is a fake OpenAI Responses upstream for scripts/custom-verify.sh.
// It answers every POST to .../responses with a short completed event stream, or with
// HTTP 400 when the body contains "verify-fail", and writes its port to the file named
// by -port-file once it listens. Used by: scripts/custom-verify.sh (smoke).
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
)

const reply = "Hello from the verify mock upstream."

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
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"list","data":[{"id":"mock","object":"model"}]}`)
		return
	}
	body, _ := io.ReadAll(r.Body)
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
	}
	json.Unmarshal(body, &req)

	item := map[string]any{"id": "msg_verify", "type": "message", "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": reply, "annotations": []any{}}}}
	base := map[string]any{"id": "resp_verify", "object": "response", "model": req.Model, "status": "in_progress", "output": []any{}}
	done := map[string]any{"id": "resp_verify", "object": "response", "model": req.Model, "status": "completed",
		"output": []any{item}, "usage": map[string]any{"input_tokens": 12, "output_tokens": 7, "total_tokens": 19}}

	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range []map[string]any{
		{"type": "response.created", "response": base},
		{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"id": "msg_verify", "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}},
		{"type": "response.output_text.delta", "item_id": "msg_verify", "output_index": 0, "content_index": 0, "delta": reply},
		{"type": "response.output_item.done", "output_index": 0, "item": item},
		{"type": "response.completed", "response": done},
	} {
		data, _ := json.Marshal(ev)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], data)
	}
}
