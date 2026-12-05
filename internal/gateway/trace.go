/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"context"
	"io"
	"net/http"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/simplyzee/leash/internal/audit"
)

// Spans carry metadata only: who called, what was decided, tokens and cost.
// Never prompts, completions, tool arguments or results.
// The tracer is looked up per request, so it follows the global provider.
func tracer() trace.Tracer { return otel.Tracer("github.com/simplyzee/leash/internal/gateway") }

// spanName is low-cardinality: only configured providers and servers are named.
func (s *Server) spanName(first, rest string) string {
	if first == "mcp" {
		if server, _ := splitPath(rest); s.Config.MCPServers[server] != nil {
			return "mcp " + server
		}
		return "mcp"
	}
	if s.Config.Providers[first] != nil {
		return "model " + first
	}
	return "gateway"
}

func callerAttributes(c *Caller) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("k8s.namespace.name", c.Pod.Namespace),
		attribute.String("k8s.pod.name", c.Pod.Name),
		attribute.String("k8s.pod.uid", string(c.PodUID)),
		attribute.String("leash.policy", c.Policy.Name),
	}
}

// annotate adds an audit event to the request's span: as a span event, and,
// for model and tool details, as span attributes.
func annotate(span trace.Span, e audit.Event) {
	attrs := []attribute.KeyValue{}
	add := func(k, v string) {
		if v != "" {
			attrs = append(attrs, attribute.String(k, v))
		}
	}
	add("leash.decision", e.Decision)
	add("leash.rule", e.Rule)
	add("leash.limit", e.Limit)
	add("leash.reason", e.Reason)
	add("gen_ai.tool.name", e.Tool)
	for d, n := range e.Redactions {
		attrs = append(attrs, attribute.Int("leash.redactions."+d, n))
	}
	span.AddEvent(e.Action, trace.WithAttributes(attrs...))

	if e.Provider != "" {
		span.SetAttributes(attribute.String("gen_ai.provider.name", e.Provider))
	}
	if e.Model != "" {
		span.SetAttributes(attribute.String("gen_ai.request.model", e.Model))
	}
	if e.Server != "" {
		span.SetAttributes(attribute.String("leash.mcp.server", e.Server))
	}
	if e.Decision != "" {
		span.SetAttributes(attribute.String("leash.decision", e.Decision))
	}
	if e.Action == audit.ActionModelUsage {
		span.SetAttributes(
			attribute.Int64("gen_ai.usage.input_tokens", e.InputTokens),
			attribute.Int64("gen_ai.usage.output_tokens", e.OutputTokens),
		)
		if e.CostMicros > 0 {
			span.SetAttributes(attribute.Float64("leash.cost_usd", float64(e.CostMicros)/1e6))
		}
	}
}

// traceID is the request's trace ID, for the audit line, or "".
func traceID(ctx context.Context) string {
	if sc := trace.SpanContextFromContext(ctx); sc.HasTraceID() {
		return sc.TraceID().String()
	}
	return ""
}

// statusRecorder notes the response status for the span. Unwrap lets the
// reverse proxy reach the real writer to flush streams.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusRecorder) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// startRequestSpan starts the server span for an agent's request, joining the
// agent's trace if it sent a traceparent.
func (s *Server) startRequestSpan(w http.ResponseWriter, r *http.Request, first, rest string) (http.ResponseWriter, *http.Request, func()) {
	ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := tracer().Start(ctx, s.spanName(first, rest),
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("http.request.method", r.Method)))
	if !span.IsRecording() {
		return w, r.WithContext(ctx), func() { span.End() }
	}
	rec := &statusRecorder{ResponseWriter: w}
	return rec, r.WithContext(ctx), func() {
		if rec.status != 0 {
			span.SetAttributes(attribute.Int("http.response.status_code", rec.status))
			if rec.status >= 500 {
				span.SetStatus(codes.Error, http.StatusText(rec.status))
			}
		}
		span.End()
	}
}

// tracingTransport makes a client span for each upstream request and passes
// its trace context on, in place of any traceparent the agent sent.
type tracingTransport struct {
	base http.RoundTripper
}

func (t tracingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !trace.SpanFromContext(req.Context()).IsRecording() {
		return t.base.RoundTrip(req)
	}
	ctx, span := tracer().Start(req.Context(), req.Method,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("http.request.method", req.Method),
			attribute.String("server.address", req.URL.Hostname()),
			attribute.String("url.path", req.URL.Path),
		))
	out := req.Clone(ctx)
	out.Header.Del("Traceparent")
	out.Header.Del("Tracestate")
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(out.Header))
	resp, err := t.base.RoundTrip(out)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "upstream request failed")
		span.End()
		return nil, err
	}
	span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
	if resp.StatusCode >= 400 {
		span.SetStatus(codes.Error, http.StatusText(resp.StatusCode))
	}
	// The span lasts until the body is read, so it covers a whole stream.
	resp.Body = &endOnClose{ReadCloser: resp.Body, end: span.End}
	return resp, nil
}

type endOnClose struct {
	io.ReadCloser
	once sync.Once
	end  func(...trace.SpanEndOption)
}

func (b *endOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() { b.end() })
	return err
}

func (s *Server) transport() http.RoundTripper {
	base := s.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	return tracingTransport{base: base}
}
