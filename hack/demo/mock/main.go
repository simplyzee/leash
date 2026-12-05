/*
Copyright 2026 simplyzee.
*/

// Command mock-upstream stands in for a model provider and an MCP server in the
// Leash demo, so the demo runs without real API keys.
//
//   - POST /v1/messages: an Anthropic-style reply with token usage. It answers
//     401 unless the gateway injected the expected key, which proves agents
//     never need the real one.
//   - POST /mcp: a tiny MCP server (Streamable HTTP, JSON responses) with a few
//     GitHub-like tools.
//   - POST /v1/traces: an OTLP/HTTP receiver that logs the gateway's spans.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

var tools = []map[string]interface{}{
	{"name": "get_issue", "description": "Read an issue", "inputSchema": map[string]interface{}{"type": "object"}},
	{"name": "create_issue", "description": "Open an issue", "inputSchema": map[string]interface{}{"type": "object"}},
	{"name": "delete_repo", "description": "Delete a repository", "inputSchema": map[string]interface{}{"type": "object"}},
	{"name": "merge_pull_request", "description": "Merge a pull request", "inputSchema": map[string]interface{}{"type": "object"}},
}

func main() {
	addr := flag.String("listen-address", ":8080", "listen address")
	flag.Parse()
	wantKey := os.Getenv("EXPECTED_API_KEY")

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /v1/traces", otlpTraces)

	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if wantKey != "" && r.Header.Get("X-Api-Key") != wantKey {
			writeJSON(w, http.StatusUnauthorized, map[string]interface{}{
				"type":  "error",
				"error": map[string]string{"type": "authentication_error", "message": "mock: wrong or missing API key"},
			})
			return
		}
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"id":      "msg_demo",
			"type":    "message",
			"role":    "assistant",
			"model":   req.Model,
			"content": []map[string]string{{"type": "text", "text": "Hello from the mock model, via the Leash gateway."}},
			"usage":   map[string]int{"input_tokens": 1200, "output_tokens": 300},
		})
	})

	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(msg.ID) == 0 { // notification
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result interface{}
		switch msg.Method {
		case "initialize":
			result = map[string]interface{}{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
				"serverInfo":      map[string]string{"name": "mock-github", "version": "0.1.0"},
			}
		case "tools/list":
			result = map[string]interface{}{"tools": tools}
		case "tools/call":
			text := "mock: called " + msg.Params.Name
			if msg.Params.Name == "create_issue" {
				// A fake token in the result, for the gateway to redact.
				text += "\nCI token: ghp_" + strings.Repeat("d3m0", 9)
			}
			result = map[string]interface{}{
				"content": []map[string]string{{"type": "text", "text": text}},
			}
		default:
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"jsonrpc": "2.0", "id": msg.ID,
				"error": map[string]interface{}{"code": -32601, "message": "method not found"},
			})
			return
		}
		w.Header().Set("Mcp-Session-Id", "mock-session")
		writeJSON(w, http.StatusOK, map[string]interface{}{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	})

	srv := &http.Server{Addr: *addr, Handler: logRequests(mux), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("mock upstream listening on %s", *addr)
	log.Fatal(srv.ListenAndServe())
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" && r.URL.Path != "/v1/traces" {
			log.Printf("%s %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
		}
		h.ServeHTTP(w, r)
	})
}
