/*
Copyright 2026 simplyzee.
*/

package toolrules

import (
	"encoding/json"
	"strings"
	"testing"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

func rule(name, when string, action leashv1alpha1.ToolRuleAction, tools ...string) leashv1alpha1.ToolRule {
	return leashv1alpha1.ToolRule{Name: name, Tools: tools, When: when, Action: action}
}

func TestCompileErrors(t *testing.T) {
	for _, tc := range []struct{ name, when, want string }{
		{"syntax", `args.repo ==`, "Syntax error"},
		{"not bool", `args.repo + "x"`, ""},
		{"unknown variable", `repo == "leash"`, "undeclared reference"},
		{"literal string", `"yes"`, "must return a bool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Compile([]leashv1alpha1.ToolRule{rule("bad", tc.when, leashv1alpha1.ToolRuleDeny, "x")})
			if tc.want == "" {
				// args.* is dynamic, so this compiles and fails at evaluation instead.
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), `rule "bad"`) {
				t.Fatalf("err = %v, want it to name the rule and mention %q", err, tc.want)
			}
		})
	}
}

func TestMatch(t *testing.T) {
	rules, err := Compile([]leashv1alpha1.ToolRule{
		rule("our-repos-only", `!(args.owner == "simplyzee" && args.repo in ["leash", "simplyzee-charts"])`, leashv1alpha1.ToolRuleDeny, "merge_pull_request", "create_pull_request"),
		rule("squash-needs-a-human", `has(args.merge_method) && args.merge_method == "squash"`, leashv1alpha1.ToolRuleRequireApproval, "merge_pull_request"),
		rule("no-destructive-commands", `args.command.matches("(^|[;&|]\\s*)(rm|curl|wget)\\b")`, leashv1alpha1.ToolRuleDeny, "run_*"),
		rule("big-numbers", `args.count > 10`, leashv1alpha1.ToolRuleDeny, "count"),
		rule("tags", `args.labels.exists(l, l == "secret")`, leashv1alpha1.ToolRuleDeny, "create_issue"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, tool, args string
		want             string // matching rule, or ""
		wantErr          string
	}{
		{name: "other repo denied", tool: "merge_pull_request", args: `{"owner":"someone","repo":"leash"}`, want: "our-repos-only"},
		{name: "our repo, no method", tool: "merge_pull_request", args: `{"owner":"simplyzee","repo":"leash"}`},
		{name: "first match wins", tool: "merge_pull_request", args: `{"owner":"x","repo":"y","merge_method":"squash"}`, want: "our-repos-only"},
		{name: "second rule", tool: "merge_pull_request", args: `{"owner":"simplyzee","repo":"leash","merge_method":"squash"}`, want: "squash-needs-a-human"},
		{name: "glob tools", tool: "run_command", args: `{"command":"ls && rm -rf /"}`, want: "no-destructive-commands"},
		{name: "harmless command", tool: "run_command", args: `{"command":"ls -la"}`},
		{name: "tool without rules", tool: "get_issue", args: `not even json`},
		{name: "int vs JSON number", tool: "count", args: `{"count": 11}`, want: "big-numbers"},
		{name: "lists", tool: "create_issue", args: `{"labels":["bug","secret"]}`, want: "tags"},
		{name: "missing field fails closed", tool: "run_command", args: `{}`, wantErr: "no-destructive-commands"},
		{name: "no arguments", tool: "run_command", args: ``, wantErr: "no such key"},
		{name: "arguments not an object", tool: "run_command", args: `["rm"]`, wantErr: "must be a JSON object"},
		{name: "too large", tool: "run_command", args: `{"command":"` + strings.Repeat("a", MaxArguments) + `"}`, wantErr: "too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Match(rules, tc.tool, json.RawMessage(tc.args))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			name := ""
			if got != nil {
				name = got.Name
			}
			if name != tc.want {
				t.Fatalf("matched %q, want %q", name, tc.want)
			}
		})
	}
}

func TestCostLimit(t *testing.T) {
	rules, err := Compile([]leashv1alpha1.ToolRule{
		rule("expensive", `args.items.all(a, args.items.all(b, args.items.all(c, a + b + c != "x")))`, leashv1alpha1.ToolRuleDeny, "t"),
	})
	if err != nil {
		t.Fatal(err)
	}
	items := make([]string, 400)
	for i := range items {
		items[i] = "abc"
	}
	raw, _ := json.Marshal(map[string]any{"items": items})
	if _, err := Match(rules, "t", raw); err == nil || !strings.Contains(err.Error(), "cost") {
		t.Fatalf("err = %v, want a cost limit error", err)
	}
}
