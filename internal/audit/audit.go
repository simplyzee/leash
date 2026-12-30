/*
Copyright 2026 simplyzee.
*/

// Package audit writes Leash's audit trail: one JSON object per line, for every
// decision the gateway and operator make. Ship it with any log collector; every
// line carries "type":"leash.audit" so it can be told apart from ordinary logs.
package audit

import (
	"encoding/json"
	"io"
	"sync"
	"time"
)

// Type marks audit lines.
const Type = "leash.audit"

// Actions.
const (
	ActionModelCall  = "model.call"  // a model API request
	ActionModelUsage = "model.usage" // tokens metered from a model response
	ActionMCPCall    = "mcp.call"    // an MCP tools/call
	ActionMCPAccess  = "mcp.access"  // any other request to an MCP server
	ActionMCPRedact  = "mcp.redact"  // secrets found in an MCP server's response
	ActionFreeze     = "policy.freeze"
	ActionUnfreeze   = "policy.unfreeze"
	// ActionScaleToZero and ActionRestore: the kill switch scaled the agents'
	// workloads to zero, and gave their replicas back.
	ActionScaleToZero = "policy.scale_to_zero"
	ActionRestore     = "policy.restore"
	// ActionRevokeLeases: the kill switch revoked an identity\'s Vault leases.
	ActionRevokeLeases = "identity.revoke_leases"
	// ActionRevokeTokens: Leash revoked the Vault tokens of an exited pod.
	ActionRevokeTokens = "identity.revoke_tokens"
	// ActionApprovalDecide: a person approved or denied a held tool call in
	// the web UI. Actor is who.
	ActionApprovalDecide = "approval.decide"
)

// Decisions.
const (
	Allowed           = "allowed"
	Denied            = "denied"
	BudgetExhausted   = "budget_exhausted"
	ApprovalRequested = "approval_requested"
	Approved          = "approved"
	ApprovalDenied    = "approval_denied"
	ApprovalError     = "approval_error"
	// RateLimited calls were refused by spec.rateLimits. The log writes at most
	// one a minute per policy and limit; see Event.Suppressed.
	RateLimited = "rate_limited"
	// Redacted: secrets were replaced in an MCP result. Withheld: the whole
	// result was replaced by an error.
	Redacted = "redacted"
	Withheld = "withheld"
)

// Event is one audit line.
type Event struct {
	Time      time.Time `json:"ts"`
	Type      string    `json:"type"`
	Source    string    `json:"source"` // gateway, operator or webui
	Action    string    `json:"action"`
	Decision  string    `json:"decision,omitempty"`
	Namespace string    `json:"namespace"`
	Policy    string    `json:"policy,omitempty"`
	Pod       string    `json:"pod,omitempty"`
	// Actor is the person who acted, for actions taken in the web UI: their
	// Kubernetes user name.
	Actor  string `json:"actor,omitempty"`
	PodUID string `json:"pod_uid,omitempty"`
	// ServiceAccount is the agent pod's ServiceAccount.
	ServiceAccount string `json:"service_account,omitempty"`
	Provider       string `json:"provider,omitempty"`
	Model          string `json:"model,omitempty"`
	Server         string `json:"server,omitempty"`
	Tool           string `json:"tool,omitempty"`
	Rule           string `json:"rule,omitempty"`  // the AgentPolicy tool rule that decided, if any
	Limit          string `json:"limit,omitempty"` // the spec.rateLimits field that was reached
	// Suppressed counts the same refusals left out of the log since the last
	// line for this policy and limit.
	Suppressed int `json:"suppressed,omitempty"`
	// Redactions counts secrets removed from an MCP result, by detector.
	// Never the secrets themselves.
	Redactions map[string]int `json:"redactions,omitempty"`
	Reason     string         `json:"reason,omitempty"`

	InputTokens  int64 `json:"input_tokens,omitempty"`
	OutputTokens int64 `json:"output_tokens,omitempty"`
	// CostMicros is what a model call cost, in millionths of a US dollar,
	// when the gateway has a price for the model.
	CostMicros int64 `json:"cost_micros,omitempty"`

	// TraceID links the line to the gateway's trace of the request, when
	// tracing is on.
	TraceID string `json:"trace_id,omitempty"`
}

// Sink receives audit events.
type Sink interface {
	Record(Event)
}

// Discard drops events.
type Discard struct{}

func (Discard) Record(Event) {}

// Multi sends each event to every sink.
type Multi []Sink

func (m Multi) Record(e Event) {
	for _, s := range m {
		s.Record(e)
	}
}

// Writer writes events as JSON lines. Lines from concurrent callers never interleave.
type Writer struct {
	Source string
	mu     sync.Mutex
	enc    *json.Encoder
	now    func() time.Time
	// limited throttles rate_limited lines, by namespace/policy/limit.
	limited map[string]*throttle
}

type throttle struct {
	last       time.Time
	suppressed int
}

// rateLimitedEvery is how often a rate_limited line is written per policy and limit.
const rateLimitedEvery = time.Minute

// NewWriter writes audit lines for source ("gateway" or "operator") to w.
func NewWriter(w io.Writer, source string) *Writer {
	return &Writer{Source: source, enc: json.NewEncoder(w), now: time.Now}
}

func (w *Writer) Record(e Event) {
	e.Type = Type
	if e.Source == "" {
		e.Source = w.Source
	}
	if e.Time.IsZero() {
		e.Time = w.now()
	}
	e.Time = e.Time.UTC()
	w.mu.Lock()
	defer w.mu.Unlock()
	if e.Decision == RateLimited && !w.letThrough(&e) {
		return
	}
	_ = w.enc.Encode(e)
}

// letThrough reports whether a rate_limited line is written, at most one a
// minute per policy and limit, counting the ones left out. Callers hold mu.
func (w *Writer) letThrough(e *Event) bool {
	if w.limited == nil {
		w.limited = map[string]*throttle{}
	}
	key := e.Namespace + "/" + e.Policy + "/" + e.Limit
	t := w.limited[key]
	if t != nil && e.Time.Sub(t.last) < rateLimitedEvery {
		t.suppressed++
		return false
	}
	if t == nil {
		if len(w.limited) > 10000 {
			w.limited = map[string]*throttle{}
		}
		t = &throttle{}
		w.limited[key] = t
	}
	e.Suppressed, t.suppressed, t.last = t.suppressed, 0, e.Time
	return true
}
