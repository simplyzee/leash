/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
	"github.com/simplyzee/leash/internal/redact"
)

// redactorCache keeps each policy generation's redactor.
type redactorCache struct {
	mu sync.Mutex
	m  map[string]redactorEntry
}

type redactorEntry struct {
	r   *redact.Redactor
	err error
}

var redactors = &redactorCache{m: map[string]redactorEntry{}}

// redactorFor returns the policy's redactor: nil when redaction is off.
func redactorFor(p *leashv1alpha1.AgentPolicy) (*redact.Redactor, error) {
	var spec *leashv1alpha1.Redaction
	if p.Spec.MCP != nil {
		spec = p.Spec.MCP.Redaction
	}
	if p.UID == "" {
		return redact.New(spec)
	}
	key := fmt.Sprintf("%s/%d", p.UID, p.Generation)
	redactors.mu.Lock()
	defer redactors.mu.Unlock()
	if e, ok := redactors.m[key]; ok {
		return e.r, e.err
	}
	r, err := redact.New(spec)
	if len(redactors.m) > 1024 {
		redactors.m = map[string]redactorEntry{}
	}
	redactors.m[key] = redactorEntry{r, err}
	return r, err
}

// redactResponse scans an MCP server's response as it passes through.
// rewrite runs on each JSON-RPC message (or batch) before it's scanned.
func (s *Server) redactResponse(resp *http.Response, red *redact.Redactor, rewrite func([]byte) []byte, note func(redact.Result)) error {
	scan := func(data []byte) []byte {
		if rewrite != nil {
			data = rewrite(data)
		}
		if red == nil {
			return data
		}
		out, res := red.Message(data)
		if res.Found() {
			note(res)
		}
		return out
	}
	switch {
	case isEventStream(resp.Header):
		resp.Body = newSSERewriter(resp.Body, scan)
		resp.Header.Del("Content-Length")
		resp.ContentLength = -1
		return nil
	case red == nil && !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json"):
		return nil
	}
	// A JSON body, or anything else when redacting: read it whole and scan it.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponse+1))
	resp.Body.Close()
	if err != nil {
		return err
	}
	if red != nil && len(body) > maxJSONResponse {
		res := redact.Result{Withheld: fmt.Sprintf("it was larger than %d MiB, too large to check for secrets", maxJSONResponse>>20)}
		note(res)
		body = rpcErrorBody(nil, "Leash: tool result withheld: "+res.Withheld)
		resp.Header.Set("Content-Type", "application/json")
	} else {
		body = scan(body)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

// noteRedaction records what redaction found in one response.
func (s *Server) noteRedaction(ctx context.Context, c *Caller, server, tool string, res redact.Result) {
	decision := audit.Redacted
	if res.Withheld != "" {
		decision = audit.Withheld
	}
	if s.Metrics != nil && s.Metrics.Redactions != nil {
		for d, n := range res.Counts {
			s.Metrics.Redactions.WithLabelValues(c.Pod.Namespace, c.Policy.Name, d).Add(float64(n))
		}
	}
	s.record(ctx, c, audit.Event{
		Action: audit.ActionMCPRedact, Decision: decision, Server: server, Tool: tool,
		Redactions: res.Counts, Reason: res.Withheld,
	})
}

func rpcErrorBody(id any, msg string) []byte {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": rpcLeashError, "message": msg},
	})
	return b
}
