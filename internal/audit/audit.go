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
	ActionFreeze     = "policy.freeze"
	ActionUnfreeze   = "policy.unfreeze"
	// ActionScaleToZero and ActionRestore: the kill switch scaled the agents'
	// workloads to zero, and gave their replicas back.
	ActionScaleToZero = "policy.scale_to_zero"
	ActionRestore     = "policy.restore"
	// ActionRevokeLeases: the kill switch revoked an identity\'s Vault leases.
	ActionRevokeLeases = "identity.revoke_leases"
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
)

// Event is one audit line.
type Event struct {
	Time      time.Time `json:"ts"`
	Type      string    `json:"type"`
	Source    string    `json:"source"` // gateway or operator
	Action    string    `json:"action"`
	Decision  string    `json:"decision,omitempty"`
	Namespace string    `json:"namespace"`
	Policy    string    `json:"policy,omitempty"`
	Pod       string    `json:"pod,omitempty"`
	PodUID    string    `json:"pod_uid,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Model     string    `json:"model,omitempty"`
	Server    string    `json:"server,omitempty"`
	Tool      string    `json:"tool,omitempty"`
	Rule      string    `json:"rule,omitempty"` // the AgentPolicy tool rule that decided, if any
	Reason    string    `json:"reason,omitempty"`

	InputTokens  int64 `json:"input_tokens,omitempty"`
	OutputTokens int64 `json:"output_tokens,omitempty"`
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
}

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
	_ = w.enc.Encode(e)
}
