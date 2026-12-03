/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"strings"
	"testing"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
)

// A fake GitHub token, built at run time so scanners don't flag this file.
var fakeToken = "ghp_" + strings.Repeat("Zz09", 9)

const callBody = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_file","arguments":{}}}`

func toolResultJSON(text string) string {
	return `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"` + text + `"}]}}`
}

func redactionEvents(h *harness) []audit.Event {
	var out []audit.Event
	for _, e := range h.audit.all() {
		if e.Action == audit.ActionMCPRedact {
			out = append(out, e)
		}
	}
	return out
}

func TestRedactsJSONResultsByDefault(t *testing.T) {
	up := newUpstream(t, "application/json", toolResultJSON("GITHUB_TOKEN="+fakeToken))
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	_, body := h.post(t, "/mcp/github", callBody)
	if strings.Contains(body, fakeToken) || !strings.Contains(body, "GITHUB_TOKEN=[REDACTED github-token]") {
		t.Fatalf("body = %s", body)
	}
	ev := redactionEvents(h)
	if len(ev) != 1 || ev[0].Decision != audit.Redacted || ev[0].Tool != "get_file" || ev[0].Redactions["github-token"] != 1 {
		t.Fatalf("events = %+v", ev)
	}
	if strings.Contains(ev[0].Reason, fakeToken) {
		t.Fatal("audit event holds the secret")
	}
}

func TestRedactsEventStreams(t *testing.T) {
	stream := "event: message\ndata: " + toolResultJSON("key "+fakeToken) + "\n\n"
	up := newUpstream(t, "text/event-stream", stream)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	_, body := h.post(t, "/mcp/github", callBody)
	if strings.Contains(body, fakeToken) || !strings.Contains(body, "[REDACTED github-token]") || !strings.Contains(body, "event: message") {
		t.Fatalf("body = %q", body)
	}
}

func TestRedactionBlock(t *testing.T) {
	up := newUpstream(t, "application/json", toolResultJSON(fakeToken))
	h := newHarness(t, testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.MCP.Redaction = &leashv1alpha1.Redaction{Action: leashv1alpha1.RedactBlock}
	}), up.URL, up.URL)

	_, body := h.post(t, "/mcp/github", callBody)
	if msg := rpcErrorMessage(t, body); !strings.Contains(msg, "tool result withheld") || !strings.Contains(msg, "github-token") {
		t.Fatalf("message = %q", msg)
	}
	if ev := redactionEvents(h); len(ev) != 1 || ev[0].Decision != audit.Withheld {
		t.Fatalf("events = %+v", ev)
	}
}

func TestRedactionOff(t *testing.T) {
	off := false
	up := newUpstream(t, "application/json", toolResultJSON(fakeToken))
	h := newHarness(t, testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.MCP.Redaction = &leashv1alpha1.Redaction{Enabled: &off}
	}), up.URL, up.URL)

	if _, body := h.post(t, "/mcp/github", callBody); !strings.Contains(body, fakeToken) {
		t.Fatalf("body = %s", body)
	}
}

func TestInvalidRedactionWithholdsResults(t *testing.T) {
	up := newUpstream(t, "application/json", toolResultJSON("fine"))
	h := newHarness(t, testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.MCP.Redaction = &leashv1alpha1.Redaction{Patterns: []leashv1alpha1.RedactionPattern{{Name: "bad", Regex: "(unclosed"}}}
	}), up.URL, up.URL)

	_, body := h.post(t, "/mcp/github", callBody)
	if msg := rpcErrorMessage(t, body); !strings.Contains(msg, "redaction settings are invalid") {
		t.Fatalf("message = %q", msg)
	}
	if up.calls() != 0 {
		t.Fatal("request reached the MCP server")
	}
}

func TestRedactionAndToolListFiltering(t *testing.T) {
	list := `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"get_issue","description":"uses ` + fakeToken + `"},{"name":"delete_repo"}]}}`
	up := newUpstream(t, "application/json", list)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	_, body := h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if strings.Contains(body, "delete_repo") || strings.Contains(body, fakeToken) || !strings.Contains(body, "get_issue") {
		t.Fatalf("body = %s", body)
	}
}

func TestRunCountsRedactions(t *testing.T) {
	store := &memRunStore{}
	rec := NewRunRecorder(store)
	rec.Record(audit.Event{Source: "gateway", Action: audit.ActionMCPRedact, Decision: audit.Redacted, Namespace: "agents", Pod: "p", PodUID: "u", Policy: "claude",
		Redactions: map[string]int{"github-token": 2, "jwt": 1}})
	if got := rec.runs["u"].status.Redactions; got != 3 {
		t.Fatalf("redactions = %d, want 3", got)
	}
}
