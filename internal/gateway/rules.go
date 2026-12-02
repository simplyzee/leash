/*
Copyright 2026 simplyzee.
*/

// Package gateway is the Leash gateway: a proxy for model APIs and MCP servers
// that enforces AgentPolicy model allowlists, token budgets and MCP tool rules.
package gateway

import (
	"encoding/json"
	"fmt"
	"path"
	"sync"
	"time"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/toolrules"
)

// Decision is the outcome for an MCP tool call.
type Decision int

const (
	Deny Decision = iota
	Allow
	NeedsApproval
)

func (d Decision) String() string {
	switch d {
	case Allow:
		return "allow"
	case NeedsApproval:
		return "needs-approval"
	default:
		return "deny"
	}
}

func matchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

// ModelAllowed reports whether p lets its agents call model.
func ModelAllowed(p *leashv1alpha1.AgentPolicy, model string) (bool, string) {
	switch {
	case p.Spec.Frozen:
		return false, "agent is frozen by its AgentPolicy kill switch"
	case p.Spec.Models == nil:
		return false, "AgentPolicy has no models section, so model calls are not allowed"
	case model == "":
		return false, "request names no model"
	case !matchAny(p.Spec.Models.Allow, model):
		return false, fmt.Sprintf("model %q is not in the AgentPolicy allowlist", model)
	}
	return true, ""
}

// ModelAPIAllowed reports whether p lets its agents use a provider at all, for
// requests that name no model (such as listing models).
func ModelAPIAllowed(p *leashv1alpha1.AgentPolicy) (bool, string) {
	switch {
	case p.Spec.Frozen:
		return false, "agent is frozen by its AgentPolicy kill switch"
	case p.Spec.Models == nil:
		return false, "AgentPolicy has no models section, so model calls are not allowed"
	}
	return true, ""
}

func serverRule(p *leashv1alpha1.AgentPolicy, server string) *leashv1alpha1.MCPServerRule {
	if p.Spec.MCP == nil {
		return nil
	}
	for i := range p.Spec.MCP.Servers {
		if p.Spec.MCP.Servers[i].Name == server {
			return &p.Spec.MCP.Servers[i]
		}
	}
	return nil
}

// ServerAllowed reports whether p lets its agents talk to an MCP server at all.
func ServerAllowed(p *leashv1alpha1.AgentPolicy, server string) (bool, string) {
	switch {
	case p.Spec.Frozen:
		return false, "agent is frozen by its AgentPolicy kill switch"
	case p.Spec.MCP == nil:
		return false, "AgentPolicy has no mcp section, so MCP calls are not allowed"
	case serverRule(p, server) == nil:
		return false, fmt.Sprintf("MCP server %q is not allowed by the AgentPolicy", server)
	}
	return true, ""
}

// ToolDecision decides one MCP tool call. Rules are checked in order:
// denyTools, requireApproval, allowTools.
func ToolDecision(p *leashv1alpha1.AgentPolicy, server, tool string) (Decision, string) {
	if ok, reason := ServerAllowed(p, server); !ok {
		return Deny, reason
	}
	rule := serverRule(p, server)
	switch {
	case matchAny(rule.DenyTools, tool):
		return Deny, fmt.Sprintf("tool %q is denied by the AgentPolicy", tool)
	case matchAny(rule.RequireApproval, tool):
		return NeedsApproval, fmt.Sprintf("tool %q requires human approval", tool)
	case len(rule.AllowTools) > 0 && !matchAny(rule.AllowTools, tool):
		return Deny, fmt.Sprintf("tool %q is not in the AgentPolicy allowTools", tool)
	}
	return Allow, ""
}

// ToolCallDecision decides one tools/call. The tool name is checked first, as
// ToolDecision does; a call that is allowed or held is then checked against the
// server's tool rules, which can deny it or hold it but never let more through.
// rule names the tool rule that decided, if one did.
func ToolCallDecision(p *leashv1alpha1.AgentPolicy, server, tool string, args json.RawMessage) (d Decision, reason, rule string) {
	d, reason = ToolDecision(p, server, tool)
	if d == Deny {
		return d, reason, ""
	}
	sr := serverRule(p, server)
	if sr == nil || len(sr.ToolRules) == 0 {
		return d, reason, ""
	}
	rules, err := compiledRules.get(p, server, sr.ToolRules)
	if err != nil {
		return Deny, fmt.Sprintf("the AgentPolicy's tool rules for MCP server %q are invalid, so its tool calls are denied: %v", server, err), ""
	}
	m, err := toolrules.Match(rules, tool, args)
	if m != nil {
		rule = m.Name
	}
	switch {
	case err != nil:
		return Deny, fmt.Sprintf("tool %q is denied because the tool rules couldn't check it: %v", tool, err), rule
	case m == nil:
		return d, reason, ""
	case m.Action == leashv1alpha1.ToolRuleRequireApproval:
		return NeedsApproval, withMessage(fmt.Sprintf("tool %q requires human approval under rule %q", tool, m.Name), m.Message), rule
	default:
		return Deny, withMessage(fmt.Sprintf("tool %q is denied by rule %q", tool, m.Name), m.Message), rule
	}
}

func withMessage(reason, msg string) string {
	if msg == "" {
		return reason
	}
	return reason + ": " + msg
}

// ruleCache keeps compiled tool rules per policy generation and server.
type ruleCache struct {
	mu sync.Mutex
	m  map[string]compiled
}

type compiled struct {
	rules []toolrules.Rule
	err   error
}

var compiledRules = &ruleCache{m: map[string]compiled{}}

func (c *ruleCache) get(p *leashv1alpha1.AgentPolicy, server string, rules []leashv1alpha1.ToolRule) ([]toolrules.Rule, error) {
	key := fmt.Sprintf("%s/%d/%s", p.UID, p.Generation, server)
	c.mu.Lock()
	defer c.mu.Unlock()
	if v, ok := c.m[key]; ok && p.UID != "" {
		return v.rules, v.err
	}
	rs, err := toolrules.Compile(rules)
	if len(c.m) > 1024 { // old generations; cheap to recompile
		c.m = map[string]compiled{}
	}
	c.m[key] = compiled{rs, err}
	return rs, err
}

const defaultApprovalTimeout = 5 * time.Minute

// approvalTimeout returns the policy's approval timeout, or the default.
func approvalTimeout(p *leashv1alpha1.AgentPolicy) time.Duration {
	if p.Spec.MCP != nil && p.Spec.MCP.ApprovalTimeout != nil {
		return p.Spec.MCP.ApprovalTimeout.Duration
	}
	return defaultApprovalTimeout
}
