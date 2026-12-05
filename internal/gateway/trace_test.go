/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/simplyzee/leash/internal/audit"
)

const (
	agentTraceID     = "4bf92f3577b34da6a3ce929d0e0e4736"
	agentSpanID      = "00f067aa0ba902b7"
	agentTraceparent = "00-" + agentTraceID + "-" + agentSpanID + "-01"
)

// withTracing installs a recording tracer provider for one test.
func withTracing(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		_ = tp.Shutdown(t.Context())
		otel.SetTracerProvider(noop.NewTracerProvider())
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
	})
	return sr
}

// waitSpan waits for an ended span with the name: the server span ends just
// after the response is written.
func waitSpan(t *testing.T, sr *tracetest.SpanRecorder, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range sr.Ended() {
			if s.Name() == name {
				return s
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	var names []string
	for _, s := range sr.Ended() {
		names = append(names, s.Name())
	}
	t.Fatalf("no span %q; ended spans: %v", name, names)
	return nil
}

func spanAttr(s sdktrace.ReadOnlySpan, key string) attribute.Value {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value
		}
	}
	return attribute.Value{}
}

func hasEvent(s sdktrace.ReadOnlySpan, name string) bool {
	for _, e := range s.Events() {
		if e.Name == name {
			return true
		}
	}
	return false
}

func TestTracingModelCall(t *testing.T) {
	sr := withTracing(t)
	up := newUpstream(t, "application/json", `{"usage":{"input_tokens":120,"output_tokens":30,"cache_read_input_tokens":50}}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`, "traceparent", agentTraceparent)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	srv := waitSpan(t, sr, "model anthropic")
	if srv.SpanKind() != trace.SpanKindServer || srv.SpanContext().TraceID().String() != agentTraceID ||
		srv.Parent().SpanID().String() != agentSpanID {
		t.Fatalf("server span kind %v trace %s parent %s; want it in the agent's trace", srv.SpanKind(),
			srv.SpanContext().TraceID(), srv.Parent().SpanID())
	}
	for k, want := range map[string]string{
		"gen_ai.provider.name": "anthropic", "gen_ai.request.model": "claude-sonnet-4-5",
		"leash.decision": "allowed", "k8s.namespace.name": "agents", "k8s.pod.name": "claude-0",
		"leash.policy": h.policy.Name,
	} {
		if got := spanAttr(srv, k).AsString(); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if in, out := spanAttr(srv, "gen_ai.usage.input_tokens").AsInt64(), spanAttr(srv, "gen_ai.usage.output_tokens").AsInt64(); in != 170 || out != 30 {
		t.Errorf("usage = %d in, %d out; want 170, 30", in, out)
	}
	if cost := spanAttr(srv, "leash.cost_usd").AsFloat64(); cost <= 0 {
		t.Errorf("leash.cost_usd = %v", cost)
	}
	if code := spanAttr(srv, "http.response.status_code").AsInt64(); code != 200 {
		t.Errorf("status code attribute = %d", code)
	}
	if !hasEvent(srv, audit.ActionModelCall) || !hasEvent(srv, audit.ActionModelUsage) {
		t.Errorf("events = %v", srv.Events())
	}

	// The upstream request is a child span, and carries its context, not the agent's.
	client := waitSpan(t, sr, http.MethodPost)
	if client.SpanKind() != trace.SpanKindClient || client.Parent().SpanID() != srv.SpanContext().SpanID() {
		t.Fatalf("client span kind %v parent %s", client.SpanKind(), client.Parent().SpanID())
	}
	tp := up.requests[0].Header.Get("Traceparent")
	if !strings.Contains(tp, agentTraceID) || !strings.Contains(tp, client.SpanContext().SpanID().String()) {
		t.Fatalf("upstream traceparent = %q, want the client span %s", tp, client.SpanContext().SpanID())
	}

	// Audit lines name the trace.
	for _, e := range h.audit.all() {
		if e.TraceID != agentTraceID {
			t.Fatalf("audit %s trace_id = %q", e.Action, e.TraceID)
		}
	}
}

func TestTracingDeniedModelCall(t *testing.T) {
	sr := withTracing(t)
	up := newUpstream(t, "application/json", `{}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	resp, _ := h.post(t, "/anthropic/v1/messages", `{"model":"claude-opus-4-5"}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d", resp.StatusCode)
	}
	srv := waitSpan(t, sr, "model anthropic")
	if d := spanAttr(srv, "leash.decision").AsString(); d != audit.Denied {
		t.Fatalf("leash.decision = %q", d)
	}
	if code := spanAttr(srv, "http.response.status_code").AsInt64(); code != http.StatusForbidden {
		t.Fatalf("status code attribute = %d", code)
	}
	// A new trace: the agent sent none.
	if srv.Parent().IsValid() {
		t.Fatal("server span has a parent")
	}
}

func TestTracingApproval(t *testing.T) {
	sr := withTracing(t)
	up := newUpstream(t, "application/json", `{"jsonrpc":"2.0","id":3,"result":{}}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)
	h.approver.approve = true

	call := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"merge_pull_request","arguments":{"pr":42}}}`
	if _, body := h.post(t, "/mcp/github", call); !strings.Contains(body, `"result"`) {
		t.Fatalf("not forwarded: %s", body)
	}
	srv := waitSpan(t, sr, "mcp github")
	ap := waitSpan(t, sr, "approval")
	if ap.Parent().SpanID() != srv.SpanContext().SpanID() {
		t.Fatal("approval span is not a child of the request span")
	}
	if !spanAttr(ap, "leash.approved").AsBool() || spanAttr(ap, "gen_ai.tool.name").AsString() != "merge_pull_request" {
		t.Fatalf("approval span attributes = %v", ap.Attributes())
	}
	if spanAttr(srv, "leash.mcp.server").AsString() != "github" || !hasEvent(srv, audit.ActionMCPCall) {
		t.Fatalf("mcp span attributes = %v, events = %v", srv.Attributes(), srv.Events())
	}
}

func TestTracingOff(t *testing.T) {
	up := newUpstream(t, "application/json", `{"usage":{"input_tokens":1,"output_tokens":1}}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`, "traceparent", agentTraceparent)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	// Without tracing, the agent's own traceparent passes through untouched.
	if tp := up.requests[0].Header.Get("Traceparent"); tp != agentTraceparent {
		t.Fatalf("upstream traceparent = %q", tp)
	}
	for _, e := range h.audit.all() {
		if e.TraceID != "" {
			t.Fatalf("audit trace_id = %q with tracing off", e.TraceID)
		}
	}
}
