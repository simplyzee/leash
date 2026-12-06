/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/simplyzee/leash/internal/audit"
	"github.com/simplyzee/leash/internal/money"
	"github.com/simplyzee/leash/internal/ratelimit"
	"github.com/simplyzee/leash/internal/redact"
)

const (
	maxRequestBody = 32 << 20
	rpcLeashError  = -32001
)

// Metrics are the gateway's Prometheus metrics.
type Metrics struct {
	Requests   *prometheus.CounterVec
	Tokens     *prometheus.CounterVec
	Redactions *prometheus.CounterVec
	Cost       *prometheus.CounterVec
}

// NewMetrics creates the gateway metrics and registers them with reg (if not nil).
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "leash_gateway_requests_total",
			Help: "Requests through the Leash gateway, by outcome.",
		}, []string{"namespace", "policy", "kind", "outcome"}),
		Tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "leash_gateway_tokens_total",
			Help: "Model tokens used through the Leash gateway.",
		}, []string{"namespace", "policy", "provider", "model", "direction"}),
		Redactions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "leash_gateway_redactions_total",
			Help: "Secrets removed from MCP results, by detector.",
		}, []string{"namespace", "policy", "detector"}),
		Cost: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "leash_gateway_cost_usd_total",
			Help: "What model calls through the Leash gateway cost, in US dollars, from the gateway's prices.",
		}, []string{"namespace", "policy", "provider", "model"}),
	}
	if reg != nil {
		reg.MustRegister(m.Requests, m.Tokens, m.Redactions, m.Cost)
	}
	return m
}

// Server is the gateway's HTTP handler.
type Server struct {
	Config   *Config
	Resolver Resolver
	Budget   *Budget
	// Limiter enforces spec.rateLimits; no rate limits if nil.
	Limiter *ratelimit.Limiter
	// RateLimited records when policies were rate limited; optional.
	RateLimited *RateLimitRecorder
	Approver    Approver
	Metrics     *Metrics
	// Audit receives every decision; nothing is recorded if nil.
	Audit audit.Sink
	Log   logr.Logger
	// Transport for upstream requests; http.DefaultTransport if nil.
	Transport http.RoundTripper
	now       func() time.Time
}

func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Server) count(c *Caller, kind, outcome string) {
	if s.Metrics != nil {
		s.Metrics.Requests.WithLabelValues(c.Pod.Namespace, c.Policy.Name, kind, outcome).Inc()
	}
}

// record sends an audit event for the caller, and adds it to the request's
// trace span.
func (s *Server) record(ctx context.Context, c *Caller, e audit.Event) {
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		annotate(span, e)
	}
	if s.Audit == nil {
		return
	}
	e.TraceID = traceID(ctx)
	e.Source = "gateway"
	e.Time = s.clock()
	e.Namespace = c.Pod.Namespace
	e.Pod = c.Pod.Name
	e.PodUID = string(c.PodUID)
	e.ServiceAccount = c.ServiceAccount
	e.Policy = c.Policy.Name
	s.Audit.Record(e)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		return
	}

	first, rest := splitPath(r.URL.Path)
	w, r, end := s.startRequestSpan(w, r, first, rest)
	defer end()
	if first == "" {
		writeHTTPError(w, http.StatusNotFound, "not_found_error", "use /<provider>/... for model APIs or /mcp/<server> for MCP servers")
		return
	}

	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	caller, err := s.Resolver.Resolve(r.Context(), ip)
	if err != nil {
		var ce *CallerError
		if errors.As(err, &ce) {
			s.Log.Info("request refused: unknown caller", "ip", ip, "reason", ce.msg)
			writeHTTPError(w, http.StatusForbidden, "permission_error", "Leash: "+ce.msg)
			return
		}
		s.Log.Error(err, "resolving caller", "ip", ip)
		writeHTTPError(w, http.StatusServiceUnavailable, "api_error", "Leash: could not identify the calling agent")
		return
	}
	trace.SpanFromContext(r.Context()).SetAttributes(callerAttributes(caller)...)

	if first == "mcp" {
		server, mcpRest := splitPath(rest)
		s.serveMCP(w, r, caller, server, mcpRest)
		return
	}
	s.serveModel(w, r, caller, first, rest)
}

// splitPath splits "/a/b/c" into "a" and "/b/c".
func splitPath(p string) (string, string) {
	p = strings.TrimPrefix(p, "/")
	if i := strings.IndexByte(p, '/'); i >= 0 {
		return p[:i], p[i:]
	}
	return p, ""
}

// ---- model APIs ----

func (s *Server) serveModel(w http.ResponseWriter, r *http.Request, c *Caller, provider, rest string) {
	up, ok := s.Config.Providers[provider]
	if !ok {
		writeHTTPError(w, http.StatusNotFound, "not_found_error", fmt.Sprintf("Leash: unknown model provider %q", provider))
		return
	}
	log := s.Log.WithValues("pod", c.Pod.String(), "policy", c.Policy.Name, "provider", provider)

	// Only the inference APIs: the rest of a provider's API would use the
	// shared key outside the model allowlist and budgets.
	reason := ""
	if !cleanPath(rest) || !up.EndpointAllowed(r.Method, rest) {
		reason = fmt.Sprintf("%s %s is not an endpoint agents may use on provider %q", r.Method, rest, provider)
	} else {
		reason = up.agentProblem(r)
	}
	if reason != "" {
		log.Info("model call refused", "reason", reason)
		s.count(c, "model", "denied")
		s.record(r.Context(), c, audit.Event{Action: audit.ActionModelCall, Decision: audit.Denied, Provider: provider, Reason: reason})
		writeHTTPError(w, http.StatusForbidden, "permission_error", "Leash: "+reason)
		return
	}

	var model string
	if r.Method == http.MethodPost {
		body, err := readBody(r)
		if err != nil {
			writeHTTPError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "Leash: "+err.Error())
			return
		}
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		var problem string
		model, problem = up.modelFor(provider, rest, body, req.Model)
		ok, reason := ModelAllowed(c.Policy, model)
		switch {
		case problem != "":
			ok, reason = false, problem
		case model == "":
			ok, reason = false, "the request names no model, so it can't be checked against the allowlist"
		}
		if !ok {
			log.Info("model call refused", "model", model, "reason", reason)
			s.count(c, "model", "denied")
			s.record(r.Context(), c, audit.Event{Action: audit.ActionModelCall, Decision: audit.Denied, Provider: provider, Model: model, Reason: reason})
			writeHTTPError(w, http.StatusForbidden, "permission_error", "Leash: "+reason)
			return
		}
		if _, priced := up.PriceFor(model); !priced && limitsOf(c.Policy).CostMicros != nil {
			reason := fmt.Sprintf("model %q has no price in the gateway config, so it can't be counted against the cost budget", model)
			log.Info("model call refused", "model", model, "reason", reason)
			s.count(c, "model", "denied")
			s.record(r.Context(), c, audit.Event{Action: audit.ActionModelCall, Decision: audit.Denied, Provider: provider, Model: model, Reason: reason})
			writeHTTPError(w, http.StatusForbidden, "permission_error", "Leash: "+reason)
			return
		}
	} else if ok, reason := ModelAPIAllowed(c.Policy); !ok {
		s.count(c, "model", "denied")
		s.record(r.Context(), c, audit.Event{Action: audit.ActionModelCall, Decision: audit.Denied, Provider: provider, Reason: reason})
		writeHTTPError(w, http.StatusForbidden, "permission_error", "Leash: "+reason)
		return
	}

	if st := s.Budget.Check(c.Policy); st.Usage.Exhausted {
		now := s.clock().UTC()
		midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		w.Header().Set("Retry-After", strconv.Itoa(int(midnight.Sub(now).Seconds())+1))
		reason := budgetReason(st)
		log.Info("model call refused: budget exhausted", "tokens", st.Usage.TotalTokens, "costMicros", st.Usage.CostMicros)
		s.count(c, "model", "budget_exhausted")
		s.record(r.Context(), c, audit.Event{Action: audit.ActionModelCall, Decision: audit.BudgetExhausted, Provider: provider, Model: model, Reason: reason})
		writeHTTPError(w, http.StatusTooManyRequests, "rate_limit_error", "Leash: "+reason+"; it resets at midnight UTC")
		return
	}

	if rl := s.limitModelCall(c.Policy); rl != nil {
		w.Header().Set("Retry-After", strconv.Itoa(rl.retrySeconds()))
		log.Info("model call refused: rate limited", "limit", rl.limit, "used", rl.res.Used, "allowed", rl.res.Allowed)
		s.count(c, "model", "rate_limited")
		s.record(r.Context(), c, audit.Event{Action: audit.ActionModelCall, Decision: audit.RateLimited, Provider: provider, Model: model, Limit: rl.limit, Reason: rl.reason()})
		s.noteRateLimited(c.Policy, rl.limit)
		writeHTTPError(w, http.StatusTooManyRequests, "rate_limit_error", "Leash: "+rl.reason())
		return
	}

	s.count(c, "model", "allowed")
	s.record(r.Context(), c, audit.Event{Action: audit.ActionModelCall, Decision: audit.Allowed, Provider: provider, Model: model})
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			route(pr, up, rest)
		},
		Transport: s.transportFor(up),
		ModifyResponse: func(resp *http.Response) error {
			resp.Body = meteredResponse(resp.Body, resp.Header.Get("Content-Type"), func(u Usage) {
				var cost int64
				if price, ok := up.PriceFor(model); ok {
					cost = price.Cost(u)
				}
				s.Budget.Add(c.Policy, u.Input, u.Output, cost)
				s.countModelTokens(c.Policy, u)
				if u.Input > 0 || u.Output > 0 {
					s.record(r.Context(), c, audit.Event{Action: audit.ActionModelUsage, Provider: provider, Model: model,
						InputTokens: u.Input, OutputTokens: u.Output, CostMicros: cost})
				}
				if s.Metrics != nil && (u.Input > 0 || u.Output > 0) {
					s.Metrics.Tokens.WithLabelValues(c.Pod.Namespace, c.Policy.Name, provider, model, "input").Add(float64(u.Input))
					s.Metrics.Tokens.WithLabelValues(c.Pod.Namespace, c.Policy.Name, provider, model, "output").Add(float64(u.Output))
				}
				if s.Metrics != nil && cost > 0 {
					s.Metrics.Cost.WithLabelValues(c.Pod.Namespace, c.Policy.Name, provider, model).Add(float64(cost) / 1e6)
				}
			})
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Error(err, "upstream request failed", "model", model)
			writeHTTPError(w, http.StatusBadGateway, "api_error", "Leash: upstream request failed")
		},
		FlushInterval: -1, // stream SSE immediately
	}
	proxy.ServeHTTP(w, r)
}

// route points the outbound request at the upstream, adding its credential.
func route(pr *httputil.ProxyRequest, up *Upstream, rest string) {
	t := up.target
	pr.Out.URL.Scheme = t.Scheme
	pr.Out.URL.Host = t.Host
	p := strings.TrimSuffix(t.Path, "/") + rest
	if p == "" {
		p = "/"
	}
	pr.Out.URL.Path = p
	pr.Out.URL.RawPath = ""
	pr.Out.Host = ""
	// Let the transport negotiate compression itself, so it decompresses the
	// response and the gateway can read usage and tool lists.
	pr.Out.Header.Del("Accept-Encoding")
	if up.managesCredentials() {
		stripCredentials(pr.Out.Header)
	}
	if a := up.Auth; a != nil {
		pr.Out.Header.Set(a.Header, a.Prefix+up.authValue)
	}
}

func isEventStream(h http.Header) bool {
	mt, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	return mt == "text/event-stream"
}

func readBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	r.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("reading request: %w", err)
	}
	if len(body) > maxRequestBody {
		return nil, fmt.Errorf("request body over %d bytes", maxRequestBody)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	return body, nil
}

// writeHTTPError writes an error both Anthropic and OpenAI clients can read.
func writeHTTPError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"type":  "error",
		"error": map[string]string{"type": typ, "message": msg},
	})
}

// ---- MCP ----

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request, c *Caller, server, rest string) {
	up, ok := s.Config.MCPServers[server]
	if !ok {
		writeRPCError(w, http.StatusNotFound, nil, fmt.Sprintf("Leash: unknown MCP server %q", server))
		return
	}
	log := s.Log.WithValues("pod", c.Pod.String(), "policy", c.Policy.Name, "server", server)

	if ok, reason := ServerAllowed(c.Policy, server); !ok {
		log.Info("MCP request refused", "reason", reason)
		s.count(c, "mcp", "denied")
		s.record(r.Context(), c, audit.Event{Action: audit.ActionMCPAccess, Decision: audit.Denied, Server: server, Reason: reason})
		writeRPCError(w, http.StatusForbidden, nil, "Leash: "+reason)
		return
	}
	red, err := redactorFor(c.Policy)
	if err != nil {
		reason := "the AgentPolicy's redaction settings are invalid, so MCP results are withheld: " + err.Error()
		log.Info("MCP request refused", "reason", reason)
		s.count(c, "mcp", "denied")
		s.record(r.Context(), c, audit.Event{Action: audit.ActionMCPAccess, Decision: audit.Denied, Server: server, Reason: reason})
		writeRPCError(w, http.StatusOK, nil, "Leash: "+reason)
		return
	}

	// Streamable HTTP uses POST for messages, GET for the event stream and
	// DELETE to end a session. Only POST may carry JSON-RPC, which is checked.
	if reason := mcpRequestProblem(r, rest); reason != "" {
		log.Info("MCP request refused", "reason", reason)
		s.count(c, "mcp", "denied")
		s.record(r.Context(), c, audit.Event{Action: audit.ActionMCPAccess, Decision: audit.Denied, Server: server, Reason: reason})
		writeRPCError(w, http.StatusBadRequest, nil, "Leash: "+reason)
		return
	}
	filterList := false
	var calls []string // tools/call names in this request, audited once it is let through
	if r.Method == http.MethodPost {
		body, err := readBody(r)
		if err != nil {
			writeRPCError(w, http.StatusRequestEntityTooLarge, nil, "Leash: "+err.Error())
			return
		}
		msgs, batch, err := parseRPC(body)
		if err != nil {
			writeRPCError(w, http.StatusBadRequest, nil, "Leash: invalid JSON-RPC: "+err.Error())
			return
		}
		for _, m := range msgs {
			switch m.Method {
			case "tools/list":
				filterList = !batch
			case "tools/call":
				var params toolCallParams
				decision, reason, rule := Deny, "the tool call's params couldn't be read", ""
				if err := json.Unmarshal(m.Params, &params); err == nil {
					decision, reason, rule = ToolCallDecision(c.Policy, server, params.Name, params.Arguments)
				}
				if decision == NeedsApproval && batch {
					decision, reason = Deny, "batched tool calls that need approval are not supported"
				}
				if decision != Deny {
					if rl := s.limitToolCall(c.Policy); rl != nil {
						log.Info("tool call refused: rate limited", "tool", params.Name, "used", rl.res.Used, "allowed", rl.res.Allowed)
						s.count(c, "mcp", "rate_limited")
						s.record(r.Context(), c, audit.Event{Action: audit.ActionMCPCall, Decision: audit.RateLimited, Server: server, Tool: params.Name, Limit: rl.limit, Reason: rl.reason()})
						s.noteRateLimited(c.Policy, rl.limit)
						writeRPCError(w, http.StatusOK, m.ID, "Leash: "+rl.reason())
						return
					}
				}
				switch decision {
				case Deny:
					log.Info("tool call refused", "tool", params.Name, "rule", rule, "reason", reason)
					s.count(c, "mcp", "denied")
					s.record(r.Context(), c, audit.Event{Action: audit.ActionMCPCall, Decision: audit.Denied, Server: server, Tool: params.Name, Rule: rule, Reason: reason})
					writeRPCError(w, http.StatusOK, m.ID, "Leash: "+reason)
					return
				case NeedsApproval:
					log.Info("tool call waiting for approval", "tool", params.Name, "rule", rule)
					s.record(r.Context(), c, audit.Event{Action: audit.ActionMCPCall, Decision: audit.ApprovalRequested, Server: server, Tool: params.Name, Rule: rule})
					actx, aspan := tracer().Start(r.Context(), "approval", trace.WithAttributes(
						attribute.String("leash.mcp.server", server), attribute.String("gen_ai.tool.name", params.Name),
						attribute.String("leash.rule", rule)))
					approved, why, err := s.Approver.Approve(actx, ApprovalRequest{
						Caller: c, Server: server, Tool: params.Name, Arguments: params.Arguments, Rule: rule,
						Timeout: approvalTimeout(c.Policy),
					})
					aspan.SetAttributes(attribute.Bool("leash.approved", approved && err == nil))
					if err != nil {
						aspan.RecordError(err)
						aspan.SetStatus(codes.Error, "approval failed")
					}
					aspan.End()
					if err != nil {
						log.Error(err, "approval failed", "tool", params.Name)
						s.count(c, "mcp", "approval_error")
						s.record(r.Context(), c, audit.Event{Action: audit.ActionMCPCall, Decision: audit.ApprovalError, Server: server, Tool: params.Name, Rule: rule, Reason: err.Error()})
						writeRPCError(w, http.StatusOK, m.ID, "Leash: approval failed")
						return
					}
					if !approved {
						log.Info("tool call not approved", "tool", params.Name, "reason", why)
						s.count(c, "mcp", "approval_denied")
						s.record(r.Context(), c, audit.Event{Action: audit.ActionMCPCall, Decision: audit.ApprovalDenied, Server: server, Tool: params.Name, Rule: rule, Reason: why})
						writeRPCError(w, http.StatusOK, m.ID, "Leash: "+why)
						return
					}
					log.Info("tool call approved", "tool", params.Name)
					s.count(c, "mcp", "approved")
					s.record(r.Context(), c, audit.Event{Action: audit.ActionMCPCall, Decision: audit.Approved, Server: server, Tool: params.Name, Rule: rule})
				}
				calls = append(calls, params.Name)
			}
		}
	}

	s.count(c, "mcp", "allowed")
	for _, tool := range calls {
		s.record(r.Context(), c, audit.Event{Action: audit.ActionMCPCall, Decision: audit.Allowed, Server: server, Tool: tool})
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			route(pr, up, rest)
		},
		Transport:     s.transport(),
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Error(err, "upstream MCP request failed")
			writeRPCError(w, http.StatusBadGateway, nil, "Leash: upstream MCP server request failed")
		},
	}
	if filterList || red != nil {
		var rewrite func([]byte) []byte
		if filterList {
			keep := func(tool string) bool {
				d, _ := ToolDecision(c.Policy, server, tool)
				return d != Deny
			}
			rewrite = func(data []byte) []byte { return filterToolList(data, keep) }
		}
		tool := ""
		if len(calls) == 1 {
			tool = calls[0]
		}
		proxy.ModifyResponse = func(resp *http.Response) error {
			return s.redactResponse(resp, red, rewrite, func(res redact.Result) {
				log.Info("redacted MCP result", "tool", tool, "secrets", res.Total(), "withheld", res.Withheld)
				s.noteRedaction(r.Context(), c, server, tool, res)
			})
		}
	}
	proxy.ServeHTTP(w, r)
}

func parseRPC(body []byte) (msgs []rpcMessage, batch bool, err error) {
	if err := checkKeys(body); err != nil {
		return nil, false, err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		err = json.Unmarshal(trimmed, &msgs)
		return msgs, true, err
	}
	var m rpcMessage
	err = json.Unmarshal(trimmed, &m)
	return []rpcMessage{m}, false, err
}

func writeRPCError(w http.ResponseWriter, status int, id json.RawMessage, msg string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]interface{}{"code": rpcLeashError, "message": msg},
	})
}

// filterToolList removes tools keep rejects from a tools/list result. Anything it
// can't parse is returned unchanged.
func filterToolList(doc []byte, keep func(string) bool) []byte {
	var msg map[string]json.RawMessage
	if json.Unmarshal(doc, &msg) != nil {
		return doc
	}
	rawResult, ok := msg["result"]
	if !ok {
		return doc
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(rawResult, &result) != nil {
		return doc
	}
	var tools []json.RawMessage
	if json.Unmarshal(result["tools"], &tools) != nil {
		return doc
	}
	kept := make([]json.RawMessage, 0, len(tools))
	for _, t := range tools {
		var named struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(t, &named) == nil && keep(named.Name) {
			kept = append(kept, t)
		}
	}
	if len(kept) == len(tools) {
		return doc
	}
	var err error
	if result["tools"], err = json.Marshal(kept); err != nil {
		return doc
	}
	if msg["result"], err = json.Marshal(result); err != nil {
		return doc
	}
	out, err := json.Marshal(msg)
	if err != nil {
		return doc
	}
	return out
}

// sseRewriter rewrites the data of each Server-Sent Event line by line.
type sseRewriter struct {
	src     io.ReadCloser
	r       *bufio.Reader
	rewrite func([]byte) []byte
	pending []byte
	err     error
}

func newSSERewriter(src io.ReadCloser, rewrite func([]byte) []byte) *sseRewriter {
	return &sseRewriter{src: src, r: bufio.NewReaderSize(src, 64<<10), rewrite: rewrite}
}

func (s *sseRewriter) Read(p []byte) (int, error) {
	for len(s.pending) == 0 {
		if s.err != nil {
			return 0, s.err
		}
		line, err := s.r.ReadBytes('\n')
		if len(line) > 0 {
			s.pending = s.rewriteLine(line)
		}
		if err != nil {
			s.err = err
		}
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

func (s *sseRewriter) rewriteLine(line []byte) []byte {
	body := bytes.TrimRight(line, "\r\n")
	data, ok := bytes.CutPrefix(body, []byte("data:"))
	if !ok {
		return line
	}
	ending := line[len(body):]
	out := append([]byte("data: "), s.rewrite(bytes.TrimSpace(data))...)
	return append(out, ending...)
}

func (s *sseRewriter) Close() error { return s.src.Close() }

// budgetReason says which daily budget ran out.
func budgetReason(st BudgetState) string {
	if st.CostSpent() {
		return fmt.Sprintf("daily cost budget of $%s spent ($%s used)",
			money.FormatUSD(*st.Limits.CostMicros), money.FormatUSD(st.Usage.CostMicros))
	}
	var limit int64
	if st.Limits.Tokens != nil {
		limit = *st.Limits.Tokens
	}
	return fmt.Sprintf("daily token budget exhausted (%d of %d tokens used)", st.Usage.TotalTokens, limit)
}

// cleanPath reports whether p has no empty, "." or ".." segments, so what the
// gateway checks is the path the upstream serves. A trailing slash is fine.
func cleanPath(p string) bool {
	if p == "" || p == "/" {
		return true
	}
	c := path.Clean(p)
	return c == p || c+"/" == p
}

// mcpRequestProblem says why an MCP request can't be passed on, or "".
func mcpRequestProblem(r *http.Request, rest string) string {
	switch r.Method {
	case http.MethodPost:
	case http.MethodGet, http.MethodDelete:
		if r.ContentLength > 0 || len(r.TransferEncoding) > 0 {
			return r.Method + " requests to MCP servers can't have a body"
		}
	default:
		return "MCP servers take POST, GET and DELETE, not " + r.Method
	}
	if !cleanPath(rest) {
		return "the path has empty, . or .. segments"
	}
	return ""
}
