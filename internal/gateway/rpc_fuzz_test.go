/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"encoding/json"
	"testing"
)

// Requests that read one way here and another way on an MCP server are refused.
func TestCheckKeysRejectsAmbiguousRequests(t *testing.T) {
	for name, body := range map[string]string{
		"method in two cases":    `{"jsonrpc":"2.0","id":1,"method":"tools/call","METHOD":"ping"}`,
		"tool name in two cases": `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delete_repo","Name":"list_repos"}}`,
		"params in two cases":    `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"a"},"Params":{"name":"b"}}`,
		"long s folds to s":      `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"a"},"paramſ":{"name":"b"}}`,
		"duplicate key":          `{"jsonrpc":"2.0","id":1,"method":"tools/call","method":"ping"}`,
		"duplicate argument":     `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"a","arguments":{"repo":"x","repo":"y"}}}`,
		"method capitalised":     `{"jsonrpc":"2.0","id":1,"Method":"tools/call"}`,
		"name in capitals":       `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"NAME":"a"}}`,
		"in a batch":             `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":2,"method":"tools/call","Method":"ping"}]`,
	} {
		if _, _, err := parseRPC([]byte(body)); err == nil {
			t.Errorf("%s: accepted %s", name, body)
		}
	}
	// Case-insensitive duplicates deeper down are ordinary arguments.
	ok := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"http","arguments":{"headers":{"Accept":"a","accept":"b"}}}}`
	if _, _, err := parseRPC([]byte(ok)); err != nil {
		t.Errorf("rejected %s: %v", ok, err)
	}
}

// exactString reads key from an object the way a case-sensitive parser does.
func exactString(t *testing.T, obj json.RawMessage, key string) (string, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(obj, &m) != nil {
		return "", false
	}
	raw, ok := m[key]
	if !ok {
		return "", true
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// Whatever the gateway accepts, it reads the method and tool name exactly as
// a case-sensitive MCP server would: a gap between the two would let a tool
// call skip the tool rules.
func FuzzParseRPC(f *testing.F) {
	for _, s := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_repos","arguments":{"repo":"x"}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","METHOD":"ping"}`,
		`{"jsonrpc":"2.0","id":1,"Method":"tools/call"}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"NAME":"a"}}`,
		`[{"jsonrpc":"2.0","id":1,"method":"tools/list"},{"id":2,"method":"tools/call","params":{"name":"b"}}]`,
		`{"method":"tools/\u0063all","params":{"n\u0061me":"x"}}`,
		` {"method":"ping"} `,
		`[]`, `null`, `"x"`, `{"method":1}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		msgs, batch, err := parseRPC(body)
		if err != nil {
			return
		}
		raws := []json.RawMessage{bytes.TrimSpace(body)}
		if batch {
			if json.Unmarshal(body, &raws) != nil {
				t.Fatalf("batch accepted but not an array: %q", body)
			}
		}
		if len(raws) != len(msgs) {
			t.Fatalf("%d messages, %d raw", len(msgs), len(raws))
		}
		for i, m := range msgs {
			method, ok := exactString(t, raws[i], "method")
			if !ok {
				continue // the server can't read it either
			}
			if method != m.Method {
				t.Fatalf("gateway reads method %q, a server reads %q: %q", m.Method, method, body)
			}
			if method != "tools/call" {
				continue
			}
			var params toolCallParams
			if json.Unmarshal(m.Params, &params) != nil {
				continue // denied
			}
			var env map[string]json.RawMessage
			_ = json.Unmarshal(raws[i], &env)
			name, ok := exactString(t, env["params"], "name")
			if ok && name != params.Name {
				t.Fatalf("gateway checks tool %q, a server runs %q: %q", params.Name, name, body)
			}
		}
	})
}

// Any gateway config either fails to load or prices every model at zero or more.
func FuzzParseConfig(f *testing.F) {
	f.Add("providers:\n  anthropic:\n    url: https://api.anthropic.com\n    prices:\n      \"claude-*\": {input: 3, output: 15, cacheRead: .nan}\n", "claude-x")
	f.Add("providers:\n  a:\n    url: https://x\n    prices:\n      \"*\": {input: 1e308, output: .inf}\n", "m")
	f.Add("providers: {a: {url: 'http://[::1', auth: {header: X, valueFromEnv: K}}}", "")
	f.Fuzz(func(t *testing.T, yaml, model string) {
		cfg, err := ParseConfig([]byte(yaml), func(string) string { return "v" })
		if err != nil {
			return
		}
		for _, up := range cfg.Providers {
			if p, ok := up.PriceFor(model); ok {
				big := Usage{Input: 1 << 62, Output: 1 << 62, CacheRead: 1 << 61, CacheWrite: 1 << 60}
				if c := p.Cost(big); c < 0 {
					t.Fatalf("negative cost %d for %q", c, model)
				}
			}
		}
	})
}
