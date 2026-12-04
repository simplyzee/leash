/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

func (h *harness) do(t *testing.T, method, path, body string) (*http.Response, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.gw.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// Agents may use the inference APIs, not the rest of a provider's API with
// the shared key.
func TestProviderEndpoints(t *testing.T) {
	up := newUpstream(t, "application/json", `{"usage":{"input_tokens":1,"output_tokens":1}}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/openai/v1/files/file-abc/content", ""},
		{http.MethodDelete, "/openai/v1/files/file-abc", ""},
		{http.MethodDelete, "/openai/v1/models/ft:gpt-4.1-mini:acme", ""},
		{http.MethodPost, "/openai/v1/batches", `{"input_file_id":"f","endpoint":"/v1/chat/completions"}`},
		{http.MethodPost, "/openai/v1/fine_tuning/jobs", `{"model":"gpt-4.1-mini","training_file":"f"}`},
		{http.MethodPost, "/anthropic/v1/messages/batches", `{"requests":[]}`},
		{http.MethodGet, "/anthropic/v1/messages", ""},
	} {
		resp, body := h.do(t, c.method, c.path, c.body)
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "is not an endpoint agents may use") {
			t.Errorf("%s %s: %d %s", c.method, c.path, resp.StatusCode, body)
		}
	}
	if up.calls() != 0 {
		t.Fatalf("%d refused requests reached the provider", up.calls())
	}

	// The inference APIs and model listing still work.
	if resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("messages: %d %s", resp.StatusCode, body)
	}
	if resp, body := h.do(t, http.MethodGet, "/openai/v1/models", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("models: %d %s", resp.StatusCode, body)
	}
}

func TestPostWithoutModelRefused(t *testing.T) {
	up := newUpstream(t, "application/json", `{}`)
	allowAll := func(p *leashv1alpha1.AgentPolicy) { p.Spec.Models.Allow = []string{"*"} }
	h := newHarness(t, testPolicy(allowAll), up.URL, up.URL)
	resp, body := h.post(t, "/openai/v1/chat/completions", `{"messages":[]}`)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "names no model") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}

func TestConfiguredEndpoints(t *testing.T) {
	u := &Upstream{Endpoints: []string{"POST /openai/deployments/*/chat/completions"}}
	if !u.EndpointAllowed("POST", "/openai/deployments/gpt4/chat/completions") {
		t.Error("configured endpoint refused")
	}
	if u.EndpointAllowed("POST", "/v1/messages") {
		t.Error("defaults apply when endpoints are set")
	}
	if !(&Upstream{}).EndpointAllowed("GET", "/v1/models/gpt-4.1") {
		t.Error("default model listing refused")
	}
	for _, bad := range []string{"post /v1/x", "POST v1/x", "POST", "POST /v1/["} {
		_, err := ParseConfig([]byte("providers:\n  a:\n    url: https://x\n    endpoints: ["+strconv.Quote(bad)+"]\n"), func(string) string { return "" })
		if err == nil || !strings.Contains(err.Error(), "endpoints") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

func TestMCPRequestShape(t *testing.T) {
	up := newUpstream(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{}}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)
	for _, c := range []struct{ method, body, want string }{
		{http.MethodPut, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delete_repo"}}`, "not PUT"},
		{http.MethodPatch, `{}`, "not PATCH"},
		{http.MethodGet, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delete_repo"}}`, "can't have a body"},
		{http.MethodDelete, `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`, "can't have a body"},
	} {
		resp, body := h.do(t, c.method, "/mcp/github", c.body)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s", c.method, resp.StatusCode, body)
		}
	}
	if up.calls() != 0 {
		t.Fatalf("%d refused requests reached the MCP server", up.calls())
	}
	if resp, body := h.do(t, http.MethodGet, "/mcp/github", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET stream: %d %s", resp.StatusCode, body)
	}
}

func TestCleanPath(t *testing.T) {
	for p, want := range map[string]bool{
		"": true, "/": true, "/v1/messages": true, "/mcp/": true,
		"/v1/models/../files": false, "/v1//files": false, "/./v1": false, "/v1/..": false,
	} {
		if got := cleanPath(p); got != want {
			t.Errorf("cleanPath(%q) = %v", p, got)
		}
	}
}
