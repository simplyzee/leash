/*
Copyright 2026 simplyzee.
*/

package redact

import (
	"strings"
	"testing"
)

// Regressions from the fuzzing work (#38): places a secret used to get through.
func TestSecretsInKeysAndTrailingValues(t *testing.T) {
	r := mustNew(t, nil)
	escaped := `ghp_a` + ghToken[5:] // the same token, with a JSON escape

	for name, in := range map[string]string{
		"object key":          `{"jsonrpc":"2.0","id":1,"result":{"` + ghToken + `":1}}`,
		"top-level key":       `{"jsonrpc":"2.0","id":1,"` + ghToken + `":1}`,
		"after the first":     `{"jsonrpc":"2.0","id":1,"result":{}}{"jsonrpc":"2.0","id":2,"result":"` + ghToken + `"}`,
		"escaped, top level":  `"` + escaped + `"`,
		"escaped, in result":  `{"jsonrpc":"2.0","id":1,"result":"` + escaped + `"}`,
		"after a bare number": `1 "` + ghToken + `"`,
	} {
		out, res := r.Message([]byte(in))
		if res.Counts["github-token"] != 1 || strings.Contains(string(out), ghToken[5:]) {
			t.Errorf("%s: %s (%+v)", name, out, res)
		}
	}

	// Two keys that redact to the same text are both kept.
	out, res := r.Message([]byte(`{"result":{"` + ghToken + `":1,"` + ghToken[:len(ghToken)-1] + `Z":2}}`))
	if res.Counts["github-token"] != 2 || !strings.Contains(string(out), `(2)`) {
		t.Errorf("colliding keys: %s", out)
	}

	// Several clean values pass through untouched.
	in := []byte(`{"a":1}` + "\n" + `{"b":2}`)
	if out, res := r.Message(in); string(out) != string(in) || res.Found() {
		t.Errorf("clean values changed: %q", out)
	}
}
