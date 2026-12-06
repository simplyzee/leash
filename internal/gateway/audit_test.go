/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
)

type memSink struct {
	mu     sync.Mutex
	events []audit.Event
}

func (m *memSink) Record(e audit.Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, e)
}

func (m *memSink) all() []audit.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]audit.Event(nil), m.events...)
}

// summary is "action decision target" per event.
func (m *memSink) summary() []string {
	var out []string
	for _, e := range m.all() {
		target := e.Model
		if e.Server != "" {
			target = e.Server + "/" + e.Tool
		}
		out = append(out, strings.Join(strings.Fields(e.Action+" "+e.Decision+" "+target), " "))
	}
	return out
}

func (m *memSink) waitFor(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(m.all()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("got %d audit events, want %d: %v", len(m.all()), n, m.summary())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAuditTrail(t *testing.T) {
	up := newUpstream(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{},"usage":{"input_tokens":10,"output_tokens":5}}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)
	h.approver.approve = true

	h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`)
	h.audit.waitFor(t, 2) // the call, then its usage
	h.post(t, "/anthropic/v1/messages", `{"model":"claude-opus-4-5"}`)
	h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delete_repo"}}`)
	h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"merge_pull_request"}}`)
	h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)

	want := []string{
		"model.call allowed claude-sonnet-4-5",
		"model.usage claude-sonnet-4-5",
		"model.call denied claude-opus-4-5",
		"mcp.call denied github/delete_repo",
		"mcp.call approval_requested github/merge_pull_request",
		"mcp.call approved github/merge_pull_request",
		"mcp.call allowed github/merge_pull_request",
	}
	if got := strings.Join(h.audit.summary(), "\n"); got != strings.Join(want, "\n") {
		t.Fatalf("audit trail:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
	for _, e := range h.audit.all() {
		if e.Namespace != "agents" || e.Pod != "claude-0" || e.PodUID != "uid-1" || e.Policy != "claude" || e.Source != "gateway" {
			t.Fatalf("event missing caller: %+v", e)
		}
	}
	if u := h.audit.all()[1]; u.InputTokens != 10 || u.OutputTokens != 5 {
		t.Fatalf("usage event = %+v", u)
	}
	if d := h.audit.all()[2]; !strings.Contains(d.Reason, "allowlist") {
		t.Fatalf("denial reason = %q", d.Reason)
	}
}

func TestAuditWriterLines(t *testing.T) {
	var buf bytes.Buffer
	w := audit.NewWriter(&buf, "gateway")
	w.Record(audit.Event{Action: audit.ActionMCPCall, Decision: audit.Denied, Namespace: "agents", Pod: "p", Server: "github", Tool: "delete_repo"})
	w.Record(audit.Event{Source: "operator", Action: audit.ActionFreeze, Namespace: "agents", Policy: "claude"})

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %q", buf.String())
	}
	var first map[string]interface{}
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if first["type"] != "leash.audit" || first["source"] != "gateway" || first["tool"] != "delete_repo" || first["ts"] == nil {
		t.Fatalf("line = %s", lines[0])
	}
	if _, ok := first["model"]; ok {
		t.Fatalf("empty fields must be omitted: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"source":"operator"`) {
		t.Fatalf("explicit source must win: %s", lines[1])
	}
}

// ---- runs ----

type memRunStore struct {
	mu    sync.Mutex
	saved map[types.NamespacedName]*leashv1alpha1.AgentRun
	fail  bool
	adds  int
}

func (m *memRunStore) Add(_ context.Context, delta *leashv1alpha1.AgentRun) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("api server unavailable")
	}
	m.adds++
	if m.saved == nil {
		m.saved = map[types.NamespacedName]*leashv1alpha1.AgentRun{}
	}
	key := types.NamespacedName{Namespace: delta.Namespace, Name: delta.Name}
	run := m.saved[key]
	if run == nil || run.Spec.PodUID != delta.Spec.PodUID {
		run = &leashv1alpha1.AgentRun{ObjectMeta: delta.ObjectMeta, Spec: delta.Spec}
		m.saved[key] = run
	}
	run.Status = MergeRunStatus(run.Status, delta.Status)
	return nil
}

func (m *memRunStore) get() *leashv1alpha1.AgentRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saved[types.NamespacedName{Namespace: "agents", Name: "claude-0"}]
}

func ev(action, decision string, mutate func(*audit.Event)) audit.Event {
	e := audit.Event{Source: "gateway", Action: action, Decision: decision, Namespace: "agents",
		Pod: "claude-0", PodUID: "uid-1", Policy: "claude", Time: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}
	if mutate != nil {
		mutate(&e)
	}
	return e
}

func TestRunRecorderCountsAndFlushes(t *testing.T) {
	store := &memRunStore{}
	r := NewRunRecorder(store)
	r.now = func() time.Time { return time.Date(2026, 11, 28, 12, 5, 0, 0, time.UTC) }
	sonnet := func(e *audit.Event) { e.Model = "claude-sonnet-4-5"; e.ServiceAccount = "claude-agent" }
	r.Record(ev(audit.ActionModelCall, audit.Allowed, func(e *audit.Event) { sonnet(e); e.TraceID = "trace-1" }))
	r.Record(ev(audit.ActionModelUsage, "", func(e *audit.Event) { sonnet(e); e.InputTokens, e.OutputTokens = 30, 10 }))
	r.Record(ev(audit.ActionModelCall, audit.BudgetExhausted, sonnet))
	r.Record(ev(audit.ActionMCPCall, audit.Denied, func(e *audit.Event) { e.Server, e.Tool, e.Reason = "github", "delete_repo", "denied" }))
	github := func(e *audit.Event) { e.Server, e.Tool = "github", "merge_pull_request" }
	r.Record(ev(audit.ActionMCPCall, audit.ApprovalRequested, github))
	r.Record(ev(audit.ActionMCPCall, audit.Approved, github))
	r.Record(ev(audit.ActionMCPCall, audit.Allowed, github))
	r.Record(audit.Event{Source: "operator", Action: audit.ActionFreeze, Namespace: "agents", Policy: "claude"}) // ignored

	if err := r.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	run := store.get()
	if run == nil {
		t.Fatal("run not saved")
	}
	if run.Spec.Policy != "claude" || run.Spec.Pod != "claude-0" || run.Spec.PodUID != "uid-1" {
		t.Fatalf("spec = %+v", run.Spec)
	}
	st := run.Status
	if st.ModelCalls != 1 || st.Tokens.Total != 40 || st.Tokens.Input != 30 || st.ToolCalls != 1 || st.Denied != 2 {
		t.Fatalf("counts = %+v", st)
	}
	if st.Approvals != (leashv1alpha1.ApprovalCounts{Requested: 1, Approved: 1}) {
		t.Fatalf("approvals = %+v", st.Approvals)
	}
	if len(st.Models) != 1 || st.Models[0].Calls != 1 || st.Models[0].InputTokens != 30 {
		t.Fatalf("models = %+v", st.Models)
	}
	if len(st.Tools) != 2 {
		t.Fatalf("tools = %+v", st.Tools)
	}
	if st.LastDenial == nil || st.LastDenial.Kind != "mcp" || st.LastDenial.Target != "github/delete_repo" {
		t.Fatalf("lastDenial = %+v", st.LastDenial)
	}
	if st.ServiceAccount != "claude-agent" || st.LastTraceID != "trace-1" {
		t.Fatalf("serviceAccount %q, lastTraceID %q", st.ServiceAccount, st.LastTraceID)
	}

	// Nothing new: no write. A failed write is kept for the next flush.
	if err := r.Flush(context.Background()); err != nil || store.adds != 1 {
		t.Fatalf("idle flush: adds %d, err %v", store.adds, err)
	}
	r.Record(ev(audit.ActionModelCall, audit.Allowed, sonnet))
	store.fail = true
	if err := r.Flush(context.Background()); err == nil {
		t.Fatal("want the store error")
	}
	store.fail = false
	r.Record(ev(audit.ActionModelCall, audit.Allowed, sonnet))
	if err := r.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.get().Status; got.ModelCalls != 3 || got.Models[0].Calls != 3 {
		t.Fatalf("after retry: modelCalls %d, models %+v", got.ModelCalls, got.Models)
	}
}

func TestRunRecordersShareARun(t *testing.T) {
	store := &memRunStore{}
	a, b := NewRunRecorder(store), NewRunRecorder(store)
	at := func(min int) func(*audit.Event) {
		return func(e *audit.Event) {
			e.Model = "claude-sonnet-4-5"
			e.Time = time.Date(2026, 11, 28, 12, min, 0, 0, time.UTC)
		}
	}
	a.Record(ev(audit.ActionModelCall, audit.Allowed, at(1)))
	b.Record(ev(audit.ActionModelCall, audit.Allowed, at(0)))
	b.Record(ev(audit.ActionModelCall, audit.Allowed, at(5)))
	_ = a.Flush(context.Background())
	_ = b.Flush(context.Background())
	st := store.get().Status
	if st.ModelCalls != 3 || st.Models[0].Calls != 3 {
		t.Fatalf("calls split across replicas must add up: %+v", st)
	}
	if st.StartedAt.Minute() != 0 || st.LastActivity.Minute() != 5 {
		t.Fatalf("startedAt %v, lastActivity %v", st.StartedAt, st.LastActivity)
	}
}

func TestMergeRunStatusKeepsOperatorFields(t *testing.T) {
	ended := metav1.NewTime(time.Date(2026, 11, 28, 13, 0, 0, 0, time.UTC))
	stored := leashv1alpha1.AgentRunStatus{Phase: leashv1alpha1.RunCompleted, EndedAt: &ended, Denied: 1}
	got := MergeRunStatus(stored, leashv1alpha1.AgentRunStatus{Denied: 2})
	if got.Phase != leashv1alpha1.RunCompleted || got.EndedAt == nil || got.Denied != 3 {
		t.Fatalf("got %+v", got)
	}
}

func TestRunRecorderCapsLists(t *testing.T) {
	store := &memRunStore{}
	r := NewRunRecorder(store)
	for i := 0; i < maxRunTools+10; i++ {
		i := i
		r.Record(ev(audit.ActionMCPCall, audit.Allowed, func(e *audit.Event) { e.Server, e.Tool = "github", strings.Repeat("t", i+1) }))
	}
	if err := r.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(store.get().Status.Tools); n != maxRunTools {
		t.Fatalf("tools = %d, want %d", n, maxRunTools)
	}
}
