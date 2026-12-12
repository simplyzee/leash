/*
Copyright 2026 simplyzee.
*/

package webui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	leashv1 "github.com/simplyzee/leash/api/v1"
	"github.com/simplyzee/leash/internal/money"
)

// Snapshot is everything the UI shows, read in one go.
type Snapshot struct {
	Now        time.Time      `json:"now"`
	Namespace  string         `json:"namespace"` // "" for all namespaces
	Totals     Totals         `json:"totals"`
	Attention  []Attention    `json:"attention"`
	Policies   []PolicyView   `json:"policies"`
	Identities []IdentityView `json:"identities"`
	Runs       []RunView      `json:"runs"`
	Approvals  []ApprovalView `json:"approvals"`
	// Warnings are lists the user isn't allowed to read, or that failed.
	Warnings []string `json:"warnings"`
}

// Totals for the overview's tiles.
type Totals struct {
	AgentsRunning   int   `json:"agentsRunning"`
	Policies        int   `json:"policies"`
	Frozen          int   `json:"frozen"`
	Pending         int   `json:"pending"`
	TokensToday     int64 `json:"tokensToday"`
	CostTodayMicro  int64 `json:"costTodayMicros"`
	CostBudgetMicro int64 `json:"costBudgetMicros"`
	// Refused counts refused calls in runs that are still running.
	Refused int64 `json:"refused"`
}

// Attention is one thing someone should look at.
type Attention struct {
	Kind      string `json:"kind"` // approval, unguarded, widened, degraded, error, frozen, budget, noIdentity
	Namespace string `json:"namespace"`
	Policy    string `json:"policy,omitempty"`
	Name      string `json:"name,omitempty"` // the ToolApproval, for approvals
	Message   string `json:"message"`
}

// Condition is a status condition worth showing.
type Condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// MCPServerView is one server's tool rules.
type MCPServerView struct {
	Name            string   `json:"name"`
	AllowTools      []string `json:"allowTools,omitempty"`
	DenyTools       []string `json:"denyTools,omitempty"`
	RequireApproval []string `json:"requireApproval,omitempty"`
	ToolRules       []string `json:"toolRules,omitempty"`
}

// PolicyView is an AgentPolicy.
type PolicyView struct {
	Namespace       string          `json:"namespace"`
	Name            string          `json:"name"`
	Phase           string          `json:"phase"`
	Backend         string          `json:"backend,omitempty"`
	Frozen          bool            `json:"frozen"`
	FrozenAt        *time.Time      `json:"frozenAt,omitempty"`
	ScaleToZero     bool            `json:"scaleToZero"`
	ScaledDown      int             `json:"scaledDown"`
	Agents          int             `json:"agents"`
	Pending         int             `json:"pending"`
	TokensToday     int64           `json:"tokensToday"`
	TokenBudget     int64           `json:"tokenBudget,omitempty"`
	CostToday       int64           `json:"costTodayMicros"`
	CostBudget      int64           `json:"costBudgetMicros,omitempty"`
	Exhausted       bool            `json:"exhausted"`
	ModelsAllowed   bool            `json:"modelsAllowed"`
	Models          []string        `json:"models,omitempty"`
	RateLimits      []string        `json:"rateLimits,omitempty"`
	Egress          []string        `json:"egress,omitempty"`
	MCP             []MCPServerView `json:"mcp,omitempty"`
	MCPAllowed      bool            `json:"mcpAllowed"`
	ApprovalTimeout string          `json:"approvalTimeout,omitempty"`
	Redaction       string          `json:"redaction,omitempty"`
	Conditions      []Condition     `json:"conditions,omitempty"`
	Identities      []string        `json:"identities,omitempty"`
}

// IdentityView is an AgentIdentity.
type IdentityView struct {
	Namespace      string      `json:"namespace"`
	Name           string      `json:"name"`
	Phase          string      `json:"phase,omitempty"`
	ServiceAccount string      `json:"serviceAccount"`
	Policy         string      `json:"policy,omitempty"`
	AuthMethod     string      `json:"authMethod,omitempty"`
	TTL            string      `json:"ttl,omitempty"`
	SecretPaths    []string    `json:"secretPaths,omitempty"`
	RevokeOnFreeze []string    `json:"revokeOnFreeze,omitempty"`
	Conditions     []Condition `json:"conditions,omitempty"`
}

// RunView is an AgentRun.
type RunView struct {
	Namespace      string                 `json:"namespace"`
	Name           string                 `json:"name"`
	Policy         string                 `json:"policy"`
	Pod            string                 `json:"pod"`
	Phase          string                 `json:"phase"`
	ServiceAccount string                 `json:"serviceAccount,omitempty"`
	StartedAt      *time.Time             `json:"startedAt,omitempty"`
	LastActivity   *time.Time             `json:"lastActivity,omitempty"`
	EndedAt        *time.Time             `json:"endedAt,omitempty"`
	Tokens         leashv1.TokenCounts    `json:"tokens"`
	CostMicros     int64                  `json:"costMicros"`
	ModelCalls     int64                  `json:"modelCalls"`
	ToolCalls      int64                  `json:"toolCalls"`
	Denied         int64                  `json:"denied"`
	Redactions     int64                  `json:"redactions"`
	Approvals      leashv1.ApprovalCounts `json:"approvals"`
	Models         []leashv1.ModelUsage   `json:"models,omitempty"`
	Tools          []leashv1.ToolUsage    `json:"tools,omitempty"`
	LastDenial     *DenialView            `json:"lastDenial,omitempty"`
	TraceID        string                 `json:"traceID,omitempty"`
}

// DenialView is a refused call.
type DenialView struct {
	Time   time.Time `json:"time"`
	Kind   string    `json:"kind"`
	Target string    `json:"target,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

// ApprovalView is a ToolApproval.
type ApprovalView struct {
	Namespace          string     `json:"namespace"`
	Name               string     `json:"name"`
	State              string     `json:"state"` // Waiting, Approved, Denied, Expired
	Policy             string     `json:"policy"`
	Pod                string     `json:"pod"`
	ServiceAccount     string     `json:"serviceAccount,omitempty"`
	Server             string     `json:"server"`
	Tool               string     `json:"tool"`
	Arguments          string     `json:"arguments,omitempty"`
	ArgumentsTruncated bool       `json:"argumentsTruncated,omitempty"`
	Rule               string     `json:"rule,omitempty"`
	CreatedAt          time.Time  `json:"createdAt"`
	ExpiresAt          *time.Time `json:"expiresAt,omitempty"`
	Reason             string     `json:"reason,omitempty"`
	DecidedBy          string     `json:"decidedBy,omitempty"`
	DecidedAt          *time.Time `json:"decidedAt,omitempty"`
}

// How much the snapshot carries.
const (
	maxRuns      = 200
	maxApprovals = 200
	// decidedWindow is how long decided and expired approvals stay listed.
	decidedWindow = 24 * time.Hour
	// rateLimitedRecent is how long a rate limit refusal counts as news.
	rateLimitedRecent = 10 * time.Minute
)

func timePtr(t *metav1.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	v := t.UTC()
	return &v
}

// approvalState says where a ToolApproval stands at now.
func approvalState(a *leashv1.ToolApproval, now time.Time) string {
	switch {
	case a.Spec.Decision != "":
		return string(a.Spec.Decision)
	case a.Spec.ExpiresAt != nil && !a.Spec.ExpiresAt.After(now):
		return "Expired"
	default:
		return "Waiting"
	}
}

func conditions(conds []metav1.Condition, types ...string) []Condition {
	var out []Condition
	for _, t := range types {
		if c := meta.FindStatusCondition(conds, t); c != nil {
			out = append(out, Condition{Type: c.Type, Status: string(c.Status), Reason: c.Reason, Message: c.Message})
		}
	}
	return out
}

func isTrue(conds []metav1.Condition, t string) (*metav1.Condition, bool) {
	c := meta.FindStatusCondition(conds, t)
	return c, c != nil && c.Status == metav1.ConditionTrue
}

func ports(ps []int32) string {
	if len(ps) == 0 {
		return ""
	}
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = strconv.Itoa(int(p))
	}
	return ":" + strings.Join(s, ",")
}

func egress(e leashv1.EgressSpec) []string {
	var out []string
	for _, f := range e.FQDNs {
		name := f.MatchName
		if name == "" {
			name = f.MatchPattern
		}
		out = append(out, name+ports(f.Ports))
	}
	for _, ep := range e.Endpoints {
		ns := ep.Namespace
		if ns == "" {
			ns = "this namespace"
		}
		out = append(out, "pods "+metav1.FormatLabelSelector(&ep.Selector)+" in "+ns+ports(ep.Ports))
	}
	for _, c := range e.CIDRs {
		s := c.CIDR + ports(c.Ports)
		if len(c.Except) > 0 {
			s += " except " + strings.Join(c.Except, ", ")
		}
		out = append(out, s)
	}
	return out
}

func policyView(p *leashv1.AgentPolicy, today string) PolicyView {
	v := PolicyView{
		Namespace: p.Namespace, Name: p.Name,
		Phase: string(p.Status.Phase), Backend: string(p.Status.Backend),
		Frozen: p.Spec.Frozen, FrozenAt: timePtr(p.Status.FrozenAt),
		ScaleToZero: p.Spec.OnFreeze != nil && p.Spec.OnFreeze.ScaleToZero,
		ScaledDown:  len(p.Status.ScaledDown),
		Egress:      egress(p.Spec.Egress),
		Conditions:  conditions(p.Status.Conditions, leashv1.ConditionReady, leashv1.ConditionDegraded, leashv1.ConditionEgressWidened),
	}
	if u := p.Status.Usage; u != nil && u.Day == today {
		v.TokensToday, v.CostToday, v.Exhausted = u.TotalTokens, u.CostMicros, u.Exhausted
	}
	if m := p.Spec.Models; m != nil {
		v.ModelsAllowed = true
		v.Models = m.Allow
		if m.DailyTokenBudget != nil {
			v.TokenBudget = *m.DailyTokenBudget
		}
		if c, err := money.ParseUSD(m.DailyCostBudget); err == nil {
			v.CostBudget = c
		}
	}
	if rl := p.Spec.RateLimits; rl != nil {
		if rl.ModelRequestsPerMinute != nil {
			v.RateLimits = append(v.RateLimits, fmt.Sprintf("%d model requests a minute", *rl.ModelRequestsPerMinute))
		}
		if rl.ModelTokensPerMinute != nil {
			v.RateLimits = append(v.RateLimits, fmt.Sprintf("%d model tokens a minute", *rl.ModelTokensPerMinute))
		}
		if rl.ToolCallsPerMinute != nil {
			v.RateLimits = append(v.RateLimits, fmt.Sprintf("%d tool calls a minute", *rl.ToolCallsPerMinute))
		}
	}
	if m := p.Spec.MCP; m != nil {
		v.MCPAllowed = true
		v.ApprovalTimeout = "5m0s"
		if m.ApprovalTimeout != nil {
			v.ApprovalTimeout = m.ApprovalTimeout.Duration.String()
		}
		v.Redaction = "on (Replace)"
		if r := m.Redaction; r != nil {
			switch {
			case r.Enabled != nil && !*r.Enabled:
				v.Redaction = "off"
			case r.Action != "":
				v.Redaction = "on (" + string(r.Action) + ")"
			}
		}
		for _, s := range m.Servers {
			sv := MCPServerView{Name: s.Name, AllowTools: s.AllowTools, DenyTools: s.DenyTools, RequireApproval: s.RequireApproval}
			for _, tr := range s.ToolRules {
				sv.ToolRules = append(sv.ToolRules, tr.Name)
			}
			v.MCP = append(v.MCP, sv)
		}
	}
	return v
}

func identityView(id *leashv1.AgentIdentity) IdentityView {
	v := IdentityView{
		Namespace: id.Namespace, Name: id.Name, Phase: string(id.Status.Phase),
		ServiceAccount: id.Spec.ServiceAccountName,
		Conditions: conditions(id.Status.Conditions, leashv1.ConditionUnguardedPods,
			leashv1.ConditionPodsWithoutIdentity, leashv1.ConditionPolicyLinked),
	}
	if id.Spec.PolicyRef != nil {
		v.Policy = id.Spec.PolicyRef.Name
	}
	if vs := id.Spec.Vault; vs != nil {
		v.AuthMethod = string(vs.AuthMethod)
		if v.AuthMethod == "" {
			v.AuthMethod = "kubernetes"
		}
		v.TTL = "15m0s"
		if vs.TTL != nil {
			v.TTL = vs.TTL.Duration.String()
		}
		v.SecretPaths, v.RevokeOnFreeze = vs.SecretPaths, vs.RevokeOnFreeze
	}
	return v
}

func runView(r *leashv1.AgentRun) RunView {
	st := r.Status
	v := RunView{
		Namespace: r.Namespace, Name: r.Name, Policy: r.Spec.Policy, Pod: r.Spec.Pod,
		Phase: string(st.Phase), ServiceAccount: st.ServiceAccount,
		StartedAt: timePtr(st.StartedAt), LastActivity: timePtr(st.LastActivity), EndedAt: timePtr(st.EndedAt),
		Tokens: st.Tokens, CostMicros: st.CostMicros, ModelCalls: st.ModelCalls, ToolCalls: st.ToolCalls,
		Denied: st.Denied, Redactions: st.Redactions, Approvals: st.Approvals,
		Models: st.Models, Tools: st.Tools, TraceID: st.LastTraceID,
	}
	if v.Phase == "" {
		v.Phase = string(leashv1.RunRunning)
	}
	if d := st.LastDenial; d != nil {
		v.LastDenial = &DenialView{Time: d.Time.UTC(), Kind: string(d.Kind), Target: d.Target, Reason: d.Reason}
	}
	return v
}

func approvalView(a *leashv1.ToolApproval, now time.Time) ApprovalView {
	return ApprovalView{
		Namespace: a.Namespace, Name: a.Name, State: approvalState(a, now),
		Policy: a.Spec.Policy, Pod: a.Spec.Pod, ServiceAccount: a.Spec.ServiceAccount,
		Server: a.Spec.Server, Tool: a.Spec.Tool,
		Arguments: a.Spec.Arguments, ArgumentsTruncated: a.Spec.ArgumentsTruncated, Rule: a.Spec.Rule,
		CreatedAt: a.CreationTimestamp.UTC(), ExpiresAt: timePtr(a.Spec.ExpiresAt),
		Reason: a.Spec.Reason, DecidedBy: a.Spec.DecidedBy, DecidedAt: timePtr(a.Spec.DecidedAt),
	}
}

func runActivity(r *RunView) time.Time {
	if r.LastActivity != nil {
		return *r.LastActivity
	}
	if r.StartedAt != nil {
		return *r.StartedAt
	}
	return time.Time{}
}

type nsName struct{ ns, name string }

// build assembles a Snapshot from the four lists.
func build(now time.Time, namespace string, policies []leashv1.AgentPolicy, identities []leashv1.AgentIdentity,
	runs []leashv1.AgentRun, approvals []leashv1.ToolApproval) *Snapshot {
	today := now.UTC().Format("2006-01-02")
	s := &Snapshot{Now: now.UTC(), Namespace: namespace,
		Attention: []Attention{}, Policies: []PolicyView{}, Identities: []IdentityView{},
		Runs: []RunView{}, Approvals: []ApprovalView{}, Warnings: []string{}}

	agents := map[nsName]int{}
	for i := range runs {
		rv := runView(&runs[i])
		if rv.Phase != string(leashv1.RunCompleted) {
			agents[nsName{rv.Namespace, rv.Policy}]++
			s.Totals.AgentsRunning++
			s.Totals.Refused += rv.Denied
		}
		s.Runs = append(s.Runs, rv)
	}
	slices.SortStableFunc(s.Runs, func(a, b RunView) int {
		if ar, br := a.Phase != string(leashv1.RunCompleted), b.Phase != string(leashv1.RunCompleted); ar != br {
			if ar {
				return -1
			}
			return 1
		}
		return runActivity(&b).Compare(runActivity(&a))
	})
	if len(s.Runs) > maxRuns {
		s.Runs = s.Runs[:maxRuns]
	}

	pending := map[nsName]int{}
	for i := range approvals {
		av := approvalView(&approvals[i], now)
		if av.State == "Waiting" {
			pending[nsName{av.Namespace, av.Policy}]++
			s.Totals.Pending++
		} else {
			done := av.CreatedAt
			if av.DecidedAt != nil {
				done = *av.DecidedAt
			} else if av.ExpiresAt != nil {
				done = *av.ExpiresAt
			}
			if now.Sub(done) > decidedWindow {
				continue
			}
		}
		s.Approvals = append(s.Approvals, av)
	}
	// Waiting first, soonest to expire first; then the most recently decided.
	slices.SortStableFunc(s.Approvals, func(a, b ApprovalView) int {
		if aw, bw := a.State == "Waiting", b.State == "Waiting"; aw != bw {
			if aw {
				return -1
			}
			return 1
		}
		if a.State == "Waiting" {
			return expiry(a).Compare(expiry(b))
		}
		return b.CreatedAt.Compare(a.CreatedAt)
	})
	if len(s.Approvals) > maxApprovals {
		s.Approvals = s.Approvals[:maxApprovals]
	}
	for _, a := range s.Approvals {
		if a.State == "Waiting" {
			s.Attention = append(s.Attention, Attention{Kind: "approval", Namespace: a.Namespace, Policy: a.Policy, Name: a.Name,
				Message: fmt.Sprintf("%s wants to call %s/%s", a.Policy, a.Server, a.Tool)})
		}
	}

	identitiesByPolicy := map[nsName][]string{}
	for i := range identities {
		iv := identityView(&identities[i])
		s.Identities = append(s.Identities, iv)
		if iv.Policy != "" {
			k := nsName{iv.Namespace, iv.Policy}
			identitiesByPolicy[k] = append(identitiesByPolicy[k], iv.Name)
		}
		if c, ok := isTrue(identities[i].Status.Conditions, leashv1.ConditionUnguardedPods); ok {
			s.Attention = append(s.Attention, Attention{Kind: "unguarded", Namespace: iv.Namespace, Policy: iv.Policy, Message: c.Message})
		}
		if c, ok := isTrue(identities[i].Status.Conditions, leashv1.ConditionPodsWithoutIdentity); ok {
			s.Attention = append(s.Attention, Attention{Kind: "noIdentity", Namespace: iv.Namespace, Policy: iv.Policy, Message: c.Message})
		}
	}
	slices.SortFunc(s.Identities, func(a, b IdentityView) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})

	for i := range policies {
		p := &policies[i]
		pv := policyView(p, today)
		k := nsName{pv.Namespace, pv.Name}
		pv.Agents, pv.Pending, pv.Identities = agents[k], pending[k], identitiesByPolicy[k]
		s.Policies = append(s.Policies, pv)
		s.Totals.Policies++
		s.Totals.TokensToday += pv.TokensToday
		s.Totals.CostTodayMicro += pv.CostToday
		s.Totals.CostBudgetMicro += pv.CostBudget

		add := func(kind, msg string) {
			s.Attention = append(s.Attention, Attention{Kind: kind, Namespace: pv.Namespace, Policy: pv.Name, Message: msg})
		}
		if pv.Phase == string(leashv1.PhaseError) {
			msg := "the operator can't enforce this policy"
			if c := meta.FindStatusCondition(p.Status.Conditions, leashv1.ConditionReady); c != nil && c.Message != "" {
				msg = c.Message
			}
			add("error", msg)
		}
		if c, ok := isTrue(p.Status.Conditions, leashv1.ConditionEgressWidened); ok {
			add("widened", c.Message)
		}
		if c, ok := isTrue(p.Status.Conditions, leashv1.ConditionDegraded); ok {
			add("degraded", c.Message)
		}
		if pv.Exhausted {
			add("budget", "today's budget is spent: model calls are refused until 00:00 UTC")
		}
		if rl := p.Status.RateLimited; rl != nil && now.Sub(rl.LastTime.Time) < rateLimitedRecent {
			add("rateLimited", fmt.Sprintf("a rate limit (%s) refused calls %s ago", rl.Limit, now.Sub(rl.LastTime.Time).Round(time.Second)))
		}
		if pv.Frozen {
			s.Totals.Frozen++
			msg := "frozen: all egress is cut and the gateway refuses every call"
			if pv.FrozenAt != nil {
				msg = "frozen since " + pv.FrozenAt.Format("2 Jan 15:04 UTC")
			}
			add("frozen", msg)
		}
	}
	slices.SortFunc(s.Policies, func(a, b PolicyView) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	// Approvals first, then problems, then frozen policies.
	order := map[string]int{"approval": 0, "error": 1, "unguarded": 2, "noIdentity": 3, "widened": 4, "degraded": 5, "budget": 6, "rateLimited": 7, "frozen": 8}
	slices.SortStableFunc(s.Attention, func(a, b Attention) int { return order[a.Kind] - order[b.Kind] })
	return s
}

func expiry(a ApprovalView) time.Time {
	if a.ExpiresAt != nil {
		return *a.ExpiresAt
	}
	return a.CreatedAt.Add(time.Hour)
}
