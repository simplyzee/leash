/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
	"github.com/simplyzee/leash/internal/money"
)

const (
	maxRunModels = 20
	maxRunTools  = 50
	// idleRunTTL is how long a run that has been written and gone quiet stays in memory.
	idleRunTTL = time.Hour
)

// RunStore persists AgentRuns, shared by every gateway replica.
type RunStore interface {
	// Add adds delta's counts to the stored run for its pod (creating it, or
	// replacing one left by an earlier pod of the same name).
	Add(ctx context.Context, delta *leashv1alpha1.AgentRun) error
}

// RunRecorder is an audit sink that keeps one AgentRun per agent pod up to
// date. Each replica counts what it handled and adds it to the stored run every
// flush interval, so an agent whose calls land on different replicas is still
// counted once, in full.
type RunRecorder struct {
	store RunStore
	now   func() time.Time

	mu   sync.Mutex
	runs map[types.UID]*runState
}

// runState is what this replica has counted for one pod since its last flush.
type runState struct {
	pod    types.NamespacedName
	uid    types.UID
	policy string
	status leashv1alpha1.AgentRunStatus
	models map[string]*leashv1alpha1.ModelUsage
	tools  map[string]*leashv1alpha1.ToolUsage
	dirty  bool
	seen   time.Time
}

// NewRunRecorder returns a RunRecorder that persists to store.
func NewRunRecorder(store RunStore) *RunRecorder {
	return &RunRecorder{store: store, now: time.Now, runs: map[types.UID]*runState{}}
}

// Record counts a gateway decision against the caller's run.
func (r *RunRecorder) Record(e audit.Event) {
	if e.Pod == "" || e.PodUID == "" || e.Source == "operator" {
		return
	}
	ts := e.Time
	if ts.IsZero() {
		ts = r.now()
	}
	t := metav1.NewTime(ts.UTC().Truncate(time.Second))

	r.mu.Lock()
	defer r.mu.Unlock()
	uid := types.UID(e.PodUID)
	s := r.runs[uid]
	if s == nil {
		s = &runState{
			pod:    types.NamespacedName{Namespace: e.Namespace, Name: e.Pod},
			uid:    uid,
			models: map[string]*leashv1alpha1.ModelUsage{},
			tools:  map[string]*leashv1alpha1.ToolUsage{},
		}
		r.runs[uid] = s
	}
	s.policy = e.Policy
	s.dirty = true
	s.seen = ts
	st := &s.status
	if e.ServiceAccount != "" {
		st.ServiceAccount = e.ServiceAccount
	}
	if e.TraceID != "" {
		st.LastTraceID = e.TraceID
	}
	if st.StartedAt == nil {
		st.StartedAt = &t
	}
	st.LastActivity = &t

	refused := e.Decision == audit.Denied || e.Decision == audit.BudgetExhausted || e.Decision == audit.RateLimited ||
		e.Decision == audit.ApprovalDenied || e.Decision == audit.ApprovalError
	if refused {
		st.Denied++
		target := e.Model
		kind := "model"
		if e.Action == audit.ActionMCPCall || e.Action == audit.ActionMCPAccess {
			kind, target = "mcp", e.Server
			if e.Tool != "" {
				target += "/" + e.Tool
			}
		}
		st.LastDenial = &leashv1alpha1.Denial{Time: t, Kind: kind, Target: target, Reason: e.Reason}
	}

	switch e.Action {
	case audit.ActionModelCall:
		if e.Decision == audit.Allowed {
			st.ModelCalls++
			if e.Model != "" {
				s.model(e.Model).Calls++
			}
		}
	case audit.ActionModelUsage:
		st.Tokens.Input = money.Sum(st.Tokens.Input, e.InputTokens)
		st.Tokens.Output = money.Sum(st.Tokens.Output, e.OutputTokens)
		st.Tokens.Total = money.Sum(st.Tokens.Total, e.InputTokens, e.OutputTokens)
		st.CostMicros = money.Sum(st.CostMicros, e.CostMicros)
		if e.Model != "" {
			m := s.model(e.Model)
			m.InputTokens = money.Sum(m.InputTokens, e.InputTokens)
			m.OutputTokens = money.Sum(m.OutputTokens, e.OutputTokens)
			m.CostMicros = money.Sum(m.CostMicros, e.CostMicros)
		}
	case audit.ActionMCPRedact:
		for _, n := range e.Redactions {
			st.Redactions += int64(n)
		}
	case audit.ActionMCPCall:
		tool := s.tool(e.Server, e.Tool)
		switch e.Decision {
		case audit.Allowed:
			st.ToolCalls++
			tool.Calls++
		case audit.ApprovalRequested:
			st.Approvals.Requested++
		case audit.Approved:
			st.Approvals.Approved++
		case audit.ApprovalDenied:
			st.Approvals.Denied++
			tool.Denied++
		default:
			if refused {
				tool.Denied++
			}
		}
	}
}

func (s *runState) model(name string) *leashv1alpha1.ModelUsage {
	m := s.models[name]
	if m == nil {
		m = &leashv1alpha1.ModelUsage{Name: name}
		s.models[name] = m
	}
	return m
}

func (s *runState) tool(server, name string) *leashv1alpha1.ToolUsage {
	k := server + "/" + name
	t := s.tools[k]
	if t == nil {
		t = &leashv1alpha1.ToolUsage{Server: server, Name: name}
		s.tools[k] = t
	}
	return t
}

// take returns the delta to add, and clears it. Callers hold r.mu.
func (s *runState) take() *leashv1alpha1.AgentRun {
	run := &leashv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.pod.Namespace, Name: s.pod.Name},
		Spec:       leashv1alpha1.AgentRunSpec{Policy: s.policy, Pod: s.pod.Name, PodUID: string(s.uid)},
		Status:     s.status,
	}
	run.Status.Models, run.Status.Tools = nil, nil
	for _, m := range s.models {
		run.Status.Models = append(run.Status.Models, *m)
	}
	for _, t := range s.tools {
		run.Status.Tools = append(run.Status.Tools, *t)
	}
	s.status = leashv1alpha1.AgentRunStatus{}
	s.models = map[string]*leashv1alpha1.ModelUsage{}
	s.tools = map[string]*leashv1alpha1.ToolUsage{}
	s.dirty = false
	return run
}

// MergeRunStatus adds delta to stored: counts add up, startedAt is the
// earliest, lastActivity and lastDenial the latest, and the model and tool
// lists are merged, sorted and capped. Phase and endedAt are stored's.
func MergeRunStatus(stored, delta leashv1alpha1.AgentRunStatus) leashv1alpha1.AgentRunStatus {
	out := *stored.DeepCopy()
	if d := delta.StartedAt; d != nil && (out.StartedAt == nil || d.Before(out.StartedAt)) {
		out.StartedAt = d.DeepCopy()
	}
	if d := delta.LastActivity; d != nil && (out.LastActivity == nil || out.LastActivity.Before(d)) {
		out.LastActivity = d.DeepCopy()
	}
	if d := delta.LastDenial; d != nil && (out.LastDenial == nil || !d.Time.Before(&out.LastDenial.Time)) {
		out.LastDenial = d.DeepCopy()
	}
	if delta.ServiceAccount != "" {
		out.ServiceAccount = delta.ServiceAccount
	}
	if delta.LastTraceID != "" {
		out.LastTraceID = delta.LastTraceID
	}
	out.Tokens.Input = money.Sum(out.Tokens.Input, delta.Tokens.Input)
	out.Tokens.Output = money.Sum(out.Tokens.Output, delta.Tokens.Output)
	out.Tokens.Total = money.Sum(out.Tokens.Total, delta.Tokens.Total)
	out.CostMicros = money.Sum(out.CostMicros, delta.CostMicros)
	out.Cost = ""
	if out.CostMicros > 0 {
		out.Cost = money.FormatUSD(out.CostMicros)
	}
	out.ModelCalls += delta.ModelCalls
	out.ToolCalls += delta.ToolCalls
	out.Denied += delta.Denied
	out.Redactions += delta.Redactions
	out.Approvals.Requested += delta.Approvals.Requested
	out.Approvals.Approved += delta.Approvals.Approved
	out.Approvals.Denied += delta.Approvals.Denied

	models := map[string]*leashv1alpha1.ModelUsage{}
	for _, list := range [][]leashv1alpha1.ModelUsage{stored.Models, delta.Models} {
		for _, m := range list {
			cur := models[m.Name]
			if cur == nil {
				cur = &leashv1alpha1.ModelUsage{Name: m.Name}
				models[m.Name] = cur
			}
			cur.Calls += m.Calls
			cur.InputTokens = money.Sum(cur.InputTokens, m.InputTokens)
			cur.OutputTokens = money.Sum(cur.OutputTokens, m.OutputTokens)
			cur.CostMicros = money.Sum(cur.CostMicros, m.CostMicros)
		}
	}
	out.Models = nil
	for _, m := range models {
		out.Models = append(out.Models, *m)
	}
	sort.Slice(out.Models, func(i, j int) bool {
		a, b := out.Models[i], out.Models[j]
		if ta, tb := a.InputTokens+a.OutputTokens, b.InputTokens+b.OutputTokens; ta != tb {
			return ta > tb
		}
		return a.Name < b.Name
	})
	if len(out.Models) > maxRunModels {
		out.Models = out.Models[:maxRunModels]
	}

	tools := map[string]*leashv1alpha1.ToolUsage{}
	for _, list := range [][]leashv1alpha1.ToolUsage{stored.Tools, delta.Tools} {
		for _, t := range list {
			k := t.Server + "/" + t.Name
			cur := tools[k]
			if cur == nil {
				cur = &leashv1alpha1.ToolUsage{Server: t.Server, Name: t.Name}
				tools[k] = cur
			}
			cur.Calls += t.Calls
			cur.Denied += t.Denied
		}
	}
	out.Tools = nil
	for _, t := range tools {
		out.Tools = append(out.Tools, *t)
	}
	sort.Slice(out.Tools, func(i, j int) bool {
		a, b := out.Tools[i], out.Tools[j]
		if ca, cb := a.Calls+a.Denied, b.Calls+b.Denied; ca != cb {
			return ca > cb
		}
		return a.Server+"/"+a.Name < b.Server+"/"+b.Name
	})
	if len(out.Tools) > maxRunTools {
		out.Tools = out.Tools[:maxRunTools]
	}
	return out
}

// Flush adds every changed run to the store.
func (r *RunRecorder) Flush(ctx context.Context) error {
	r.mu.Lock()
	var pending []*leashv1alpha1.AgentRun
	now := r.now()
	for uid, s := range r.runs {
		switch {
		case s.dirty:
			pending = append(pending, s.take())
		case now.Sub(s.seen) > idleRunTTL:
			delete(r.runs, uid)
		}
	}
	r.mu.Unlock()

	var errs []error
	for _, delta := range pending {
		if err := r.store.Add(ctx, delta); err != nil {
			errs = append(errs, err)
			r.restore(delta)
		}
	}
	return errors.Join(errs...)
}

// restore puts back a delta that could not be written, for the next flush.
func (r *RunRecorder) restore(delta *leashv1alpha1.AgentRun) {
	r.mu.Lock()
	defer r.mu.Unlock()
	uid := types.UID(delta.Spec.PodUID)
	s := r.runs[uid]
	if s == nil {
		s = &runState{pod: types.NamespacedName{Namespace: delta.Namespace, Name: delta.Name}, uid: uid,
			policy: delta.Spec.Policy, models: map[string]*leashv1alpha1.ModelUsage{}, tools: map[string]*leashv1alpha1.ToolUsage{}, seen: r.now()}
		r.runs[uid] = s
	}
	merged := MergeRunStatus(delta.Status, s.take().Status)
	s.status = merged
	for i := range merged.Models {
		m := merged.Models[i]
		s.models[m.Name] = &m
	}
	for i := range merged.Tools {
		t := merged.Tools[i]
		s.tools[t.Server+"/"+t.Name] = &t
	}
	s.status.Models, s.status.Tools = nil, nil
	s.dirty = true
}

// Run flushes every interval until ctx ends, then once more.
func (r *RunRecorder) Run(ctx context.Context, interval time.Duration, onError func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := r.Flush(flushCtx); err != nil && onError != nil {
				onError(err)
			}
			return
		case <-t.C:
			if err := r.Flush(ctx); err != nil && onError != nil {
				onError(err)
			}
		}
	}
}

// KubeRunStore stores runs as AgentRun objects. Writes are read-modify-write
// guarded by resourceVersion, so replicas adding at once never lose counts.
type KubeRunStore struct {
	Client client.Client
	// Reader reads current runs; use an uncached reader. Defaults to Client.
	Reader client.Reader
}

func (k *KubeRunStore) Add(ctx context.Context, delta *leashv1alpha1.AgentRun) error {
	reader := k.Reader
	if reader == nil {
		reader = k.Client
	}
	key := client.ObjectKeyFromObject(delta)
	var err error
	for i := 0; i < maxConflictRetries; i++ {
		run := &leashv1alpha1.AgentRun{}
		err = reader.Get(ctx, key, run)
		switch {
		case apierrors.IsNotFound(err):
			if err = k.create(ctx, delta); err != nil && !apierrors.IsAlreadyExists(err) {
				return err
			}
			continue // another replica may have created it first; read it back
		case err != nil:
			return err
		case run.Spec.PodUID != delta.Spec.PodUID:
			// An earlier pod with the same name. Its record is replaced.
			if err = k.Client.Delete(ctx, run, client.Preconditions{UID: &run.UID}); client.IgnoreNotFound(err) != nil &&
				!apierrors.IsConflict(err) {
				return err
			}
			continue
		}

		st := MergeRunStatus(run.Status, delta.Status)
		if st.Phase == "" {
			st.Phase = leashv1alpha1.RunRunning
		}
		// The operator owns phase and endedAt; they are only set here to mark a
		// new run Running.
		status := map[string]interface{}{
			"startedAt":    st.StartedAt,
			"lastActivity": st.LastActivity,
			"tokens":       map[string]int64{"input": st.Tokens.Input, "output": st.Tokens.Output, "total": st.Tokens.Total},
			"costMicros":   st.CostMicros,
			"cost":         nilIfEmpty(st.Cost),
			"modelCalls":   st.ModelCalls,
			"toolCalls":    st.ToolCalls,
			"denied":       st.Denied,
			"redactions":   st.Redactions,
			"approvals": map[string]int64{
				"requested": st.Approvals.Requested, "approved": st.Approvals.Approved, "denied": st.Approvals.Denied,
			},
			"models":     st.Models,
			"tools":      st.Tools,
			"lastDenial": st.LastDenial,
		}
		if st.ServiceAccount != "" {
			status["serviceAccount"] = st.ServiceAccount
		}
		if st.LastTraceID != "" {
			status["lastTraceID"] = st.LastTraceID
		}
		if run.Status.Phase == "" {
			status["phase"] = leashv1alpha1.RunRunning
		}
		var patch []byte
		patch, err = json.Marshal(map[string]interface{}{
			"metadata": map[string]interface{}{"resourceVersion": run.ResourceVersion},
			"status":   status,
		})
		if err != nil {
			return err
		}
		err = k.Client.Status().Patch(ctx, run, client.RawPatch(types.MergePatchType, patch))
		switch {
		case err == nil:
			return nil
		case apierrors.IsConflict(err):
			continue
		case apierrors.IsNotFound(err):
			continue // deleted under us (retention, or a pod-name reuse): start again
		default:
			return err
		}
	}
	return err
}

func (k *KubeRunStore) create(ctx context.Context, delta *leashv1alpha1.AgentRun) error {
	return k.Client.Create(ctx, &leashv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: delta.Namespace,
			Name:      delta.Name,
			Labels:    map[string]string{"leash.simplyzee.dev/policy": delta.Spec.Policy},
		},
		Spec: delta.Spec,
	})
}
