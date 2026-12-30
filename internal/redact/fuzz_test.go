/*
Copyright 2026 simplyzee.
*/

package redact

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

func fuzzRedactor(t *testing.T) *Redactor {
	t.Helper()
	return mustNew(t, &leashv1.Redaction{Detectors: []string{Default, "password-assignment"}})
}

func seedSecrets(f *testing.F) {
	for _, s := range []string{
		ghToken, awsKey, jwtToken, pem, pemHeader + "\ncut off",
		"password=hunter22", `"api_key": "abcdef123456"`, "DB_PASSWORD=s3cr3tvalue",
		"sk-ant-" + strings.Repeat("x", 24), "glpat-" + strings.Repeat("y", 20),
		"xoxb-" + strings.Repeat("1", 12), "AIza" + strings.Repeat("z", 35),
	} {
		f.Add(s)
		f.Add("before " + s + " after")
		f.Add(string(toolResult(s)))
		// Shapes that have hidden secrets before: object keys, a second JSON
		// value, a top-level string with escapes.
		key, _ := json.Marshal(map[string]any{"result": map[string]any{s: 1}})
		f.Add(string(key))
		f.Add(`{"jsonrpc":"2.0","id":1,"result":{}}` + string(toolResult(s)))
		str, _ := json.Marshal(s)
		f.Add(strings.ReplaceAll(string(str), "a", `\u0061`))
	}
	f.Add(`{"a":1}{"result":"x"}`)
	f.Add(`[{"result":{"k":"v"}}, 1, "s"]`)
	f.Add(`{"result":{"content":[{"type":"image","data":"QUJD"}]}}`)
	f.Add(`1E700`)
}

// Redacting twice finds nothing the second time: no secret survives, and the
// replacement text never looks like a secret.
func FuzzString(f *testing.F) {
	seedSecrets(f)
	f.Fuzz(func(t *testing.T, s string) {
		r := fuzzRedactor(t)
		out := r.String(s, map[string]int{})
		again := map[string]int{}
		if r.String(out, again); len(again) > 0 {
			t.Fatalf("second pass found %v in %q (from %q)", again, out, s)
		}
	})
}

// Whatever an MCP server sends, no string the client can decode from the
// output, key or value, still holds a secret. Valid JSON stays valid JSON.
func FuzzMessage(f *testing.F) {
	seedSecrets(f)
	f.Fuzz(func(t *testing.T, s string) {
		r := fuzzRedactor(t)
		out, res := r.Message([]byte(s))
		if res.Withheld != "" {
			return
		}
		_, inJSON := splitJSON([]byte(s))
		values, outJSON := splitJSON(out)
		if inJSON && !outJSON {
			t.Fatalf("valid JSON in, invalid out: %q -> %q", s, out)
		}
		if !outJSON {
			if again := r.String(string(out), map[string]int{}); again != string(out) {
				t.Fatalf("text output still has a secret: %q", out)
			}
			return
		}
		for _, v := range values {
			dec := json.NewDecoder(bytes.NewReader(v))
			dec.UseNumber() // as the redactor does: 1E700 is valid JSON, but overflows a float64
			var x any
			if err := dec.Decode(&x); err != nil && err != io.EOF {
				t.Fatalf("decode %q: %v", v, err)
			}
			eachString(x, true, func(str string) {
				if again := r.String(str, map[string]int{}); again != str {
					t.Fatalf("output still has a secret in %q (input %q, output %q)", str, s, out)
				}
			})
		}
	})
}

// eachString calls fn on every string and key in v, skipping what the
// redactor deliberately leaves alone: binary payloads, and a message's
// jsonrpc, id and method.
func eachString(v any, top bool, fn func(string)) {
	switch t := v.(type) {
	case string:
		fn(t)
	case []any:
		for _, e := range t {
			eachString(e, top, fn) // a batch's elements are messages too
		}
	case map[string]any:
		typ, _ := t["type"].(string)
		media := typ == "image" || typ == "audio"
		for k, e := range t {
			fn(k)
			if k == "blob" || (media && k == "data") || (top && (k == "jsonrpc" || k == "id" || k == "method")) {
				continue
			}
			eachString(e, false, fn)
		}
	}
}
