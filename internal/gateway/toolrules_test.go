/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
)

var policyUIDs atomic.Int64

// rulesPolicy has a fresh UID each time: compiled rules are cached by UID and generation.
func rulesPolicy(rules ...leashv1alpha1.ToolRule) *leashv1alpha1.AgentPolicy {
	return testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.UID = types.UID(fmt.Sprintf("uid-%d", policyUIDs.Add(1)))
		p.Generation = 1
		p.Spec.MCP.Servers[0].AllowTools = []string{"get_*", "merge_pull_request", "run_command"}
		p.Spec.MCP.Servers[0].ToolRules = rules
	})
}

var (
	ourRepos = leashv1alpha1.ToolRule{
		Name: "our-repos-only", Tools: []string{"merge_pull_request", "get_*"},
		When:   `!(args.owner == "simplyzee" && args.repo == "leash")`,
		Action: leashv1alpha1.ToolRuleDeny, Message: "only simplyzee/leash",
	}
	holdRm = leashv1alpha1.ToolRule{
		Name: "hold-rm", Tools: []string{"run_command", "delete_*", "create_issue"},
		When:   `args.command.startsWith("rm ")`,
		Action: leashv1alpha1.ToolRuleRequireApproval,
	}
)

func TestToolCallDecision(t *testing.T) {
	p := rulesPolicy(ourRepos, holdRm)
	for _, c := range []struct {
		tool, args string
		want       Decision
		wantRule   string
		wantReason string
	}{
		{"get_issue", `{"owner":"simplyzee","repo":"leash"}`, Allow, "", ""},
		{"get_issue", `{"owner":"evil","repo":"x"}`, Deny, "our-repos-only", `denied by rule "our-repos-only": only simplyzee/leash`},
		// requireApproval by name, and the rule passes: still held.
		{"merge_pull_request", `{"owner":"simplyzee","repo":"leash"}`, NeedsApproval, "", ""},
		// requireApproval by name, but the rule denies: denied.
		{"merge_pull_request", `{"owner":"evil","repo":"leash"}`, Deny, "our-repos-only", ""},
		{"run_command", `{"command":"rm -rf /tmp/x"}`, NeedsApproval, "hold-rm", `under rule "hold-rm"`},
		{"run_command", `{"command":"ls"}`, Allow, "", ""},
		{"run_command", `{}`, Deny, "hold-rm", "couldn't check it"},
		// Name rules come first: a rule can't hold a denied or unlisted tool.
		{"delete_repo", `{"command":"rm x"}`, Deny, "", "denied by the AgentPolicy"},
		{"create_issue", `{"command":"rm x"}`, Deny, "", "not in the AgentPolicy allowTools"},
	} {
		d, reason, rule := ToolCallDecision(p, "github", c.tool, json.RawMessage(c.args))
		if d != c.want || rule != c.wantRule || !strings.Contains(reason, c.wantReason) {
			t.Errorf("%s %s = %s, rule %q, %q; want %s, rule %q, reason containing %q",
				c.tool, c.args, d, rule, reason, c.want, c.wantRule, c.wantReason)
		}
	}
}

func TestToolCallDecisionInvalidRules(t *testing.T) {
	p := rulesPolicy(leashv1alpha1.ToolRule{Name: "typo", Tools: []string{"run_command"}, When: `args.command ==`, Action: leashv1alpha1.ToolRuleDeny})
	// Every call to the server is denied, even tools the broken rule doesn't name.
	for _, tool := range []string{"run_command", "get_issue"} {
		d, reason, _ := ToolCallDecision(p, "github", tool, json.RawMessage(`{}`))
		if d != Deny || !strings.Contains(reason, "tool rules") || !strings.Contains(reason, `rule "typo"`) {
			t.Errorf("%s = %s, %q; want deny naming the invalid rule", tool, d, reason)
		}
	}
}

func TestMCPToolRuleDeniesAndRecordsRule(t *testing.T) {
	up := newUpstream(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{}}`)
	h := newHarness(t, rulesPolicy(ourRepos), up.URL, up.URL)

	_, body := h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_issue","arguments":{"owner":"evil","repo":"x"}}}`)
	if msg := rpcErrorMessage(t, body); !strings.Contains(msg, `rule "our-repos-only"`) {
		t.Fatalf("message = %q", msg)
	}
	if up.calls() != 0 {
		t.Fatal("call denied by a tool rule reached the MCP server")
	}
	var found bool
	for _, e := range h.audit.all() {
		if e.Action == audit.ActionMCPCall && e.Decision == audit.Denied && e.Rule == "our-repos-only" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no denied audit event naming the rule: %+v", h.audit.all())
	}

	_, body = h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_issue","arguments":{"owner":"simplyzee","repo":"leash"}}}`)
	if !strings.Contains(body, `"result"`) || up.calls() != 1 {
		t.Fatalf("allowed call not forwarded: %s", body)
	}
}

func TestMCPToolRuleHoldsWithRule(t *testing.T) {
	up := newUpstream(t, "application/json", `{"jsonrpc":"2.0","id":6,"result":{}}`)
	h := newHarness(t, rulesPolicy(holdRm), up.URL, up.URL)
	h.approver.approve = true

	_, body := h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"run_command","arguments":{"command":"rm -rf build"}}}`)
	if !strings.Contains(body, `"result"`) || len(h.approver.got) != 1 || h.approver.got[0].Rule != "hold-rm" {
		t.Fatalf("want an approval request naming the rule; body %s, requests %+v", body, h.approver.got)
	}
}
