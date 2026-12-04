/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// checkKeys rejects a JSON-RPC request body that two JSON parsers could read
// differently:
//   - any object that repeats a key,
//   - a message, or its params, with two keys that differ only in case, and
//   - a JSON-RPC field name in any case but the standard one ("Method").
//
// Go's encoding/json matches field names case-insensitively and takes the
// last match; most MCP servers match exactly. Without this check,
// {"method":"tools/call","METHOD":"ping"} reads as ping here but runs as a
// tool call on the server, skipping the tool rules.
func checkKeys(body []byte) error {
	type frame struct {
		obj, fold, envelope, wantKey bool
		key                          string
		keys                         map[string]bool
	}
	var stack []*frame
	top := func() *frame {
		if len(stack) == 0 {
			return nil
		}
		return stack[len(stack)-1]
	}
	valueDone := func() {
		if f := top(); f != nil && f.obj {
			f.wantKey = true
		}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		parent := top()
		if parent != nil && parent.obj && parent.wantKey {
			if tok == json.Delim('}') {
				stack = stack[:len(stack)-1]
				valueDone()
				continue
			}
			k, _ := tok.(string)
			norm := k
			if parent.fold {
				norm = foldKey(k)
				if rpcFields[norm] && k != norm {
					return fmt.Errorf("key %q must be written %q", k, norm)
				}
			}
			if parent.keys[norm] {
				return fmt.Errorf("key %q appears more than once", k)
			}
			parent.keys[norm] = true
			parent.key, parent.wantKey = k, false
			continue
		}
		switch tok {
		case json.Delim('{'):
			// A message is the body itself or an element of a batch.
			envelope := parent == nil || (!parent.obj && len(stack) == 1)
			params := parent != nil && parent.envelope && foldKey(parent.key) == "params"
			stack = append(stack, &frame{obj: true, fold: envelope || params, envelope: envelope, wantKey: true, keys: map[string]bool{}})
		case json.Delim('['):
			stack = append(stack, &frame{})
		case json.Delim(']'):
			stack = stack[:len(stack)-1]
			valueDone()
		default:
			valueDone()
		}
	}
}

// rpcFields are the JSON-RPC and tools/call field names the gateway reads.
var rpcFields = map[string]bool{"jsonrpc": true, "id": true, "method": true, "params": true, "name": true, "arguments": true}

// foldKey folds a key the way encoding/json matches field names, so "ſ"
// (U+017F) matches "s" and the Kelvin sign matches "k".
func foldKey(k string) string {
	return strings.Map(func(r rune) rune { return unicode.ToLower(unicode.ToUpper(r)) }, k)
}
