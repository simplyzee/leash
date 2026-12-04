/*
Copyright 2026 simplyzee.
*/

package toolrules

import (
	"encoding/json"
	"testing"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

// Whatever arguments an agent sends, matching never panics, gives the same
// answer twice, and an argument that can't be read is an error (so the call is
// denied), not a silent non-match.
func FuzzMatch(f *testing.F) {
	rules, err := Compile([]leashv1alpha1.ToolRule{
		{Name: "prod", Tools: []string{"deploy"}, When: `args.env == "prod"`},
		{Name: "big", Tools: []string{"*"}, When: `has(args.count) && args.count > 100`},
		{Name: "path", Tools: []string{"write_*"}, When: `args.path.startsWith("/etc") || args.path.contains("..")`},
		{Name: "any", Tools: []string{"*"}, When: `args.exists(k, k.startsWith("x-"))`},
	})
	if err != nil {
		f.Fatal(err)
	}
	for _, s := range []string{
		`{"env":"prod"}`, `{"count":101}`, `{"count":"101"}`, `{"path":"/etc/passwd"}`,
		`{"path":42}`, `{"x-y":1}`, `null`, ``, `[]`, `"s"`, `{"count":1e400}`,
		`{"env":"prod","env":"dev"}`, `{"a":{"b":[1,{"c":null}]}}`,
	} {
		for _, tool := range []string{"deploy", "write_file", "read"} {
			f.Add(tool, []byte(s))
		}
	}
	f.Fuzz(func(t *testing.T, tool string, args []byte) {
		r1, err1 := Match(rules, tool, json.RawMessage(args))
		r2, err2 := Match(rules, tool, json.RawMessage(args))
		if (err1 == nil) != (err2 == nil) || (r1 == nil) != (r2 == nil) || (r1 != nil && r1.Name != r2.Name) {
			t.Fatalf("different answers for %q %q", tool, args)
		}
		if _, perr := parseArgs(json.RawMessage(args)); perr != nil && err1 == nil && r1 == nil {
			for _, r := range rules {
				if r.Applies(tool) {
					t.Fatalf("unreadable arguments %q matched nothing without an error", args)
				}
			}
		}
	})
}
