/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

func providerPolicy() *leashv1alpha1.AgentPolicy {
	return testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.Models.Allow = []string{"gemini-2.5-flash", "*anthropic.claude-sonnet-*", "gpt-4o"}
		budget := int64(1_000_000)
		p.Spec.Models.DailyTokenBudget = &budget
	})
}

func TestGeminiProvider(t *testing.T) {
	up := newUpstream(t, "application/json", `{"candidates":[],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":5}}`)
	h := newHarnessWithConfig(t, providerPolicy(), fmt.Sprintf(`
providers:
  gemini:
    kind: gemini
    url: %s
    auth: {header: x-goog-api-key, valueFromEnv: GEMINI_API_KEY}
`, up.URL), map[string]string{"GEMINI_API_KEY": "gateway-key"})

	resp, body := h.post(t, "/gemini/v1beta/models/gemini-2.5-flash:generateContent", `{"contents":[]}`, "x-goog-api-key", "agent-key")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	got := up.requests[0]
	if got.URL.Path != "/v1beta/models/gemini-2.5-flash:generateContent" || got.Header.Get("X-Goog-Api-Key") != "gateway-key" {
		t.Fatalf("upstream got %s with key %q", got.URL.Path, got.Header.Get("X-Goog-Api-Key"))
	}
	h.waitUsed(t, 125)

	// The model in the path is checked against the allowlist.
	resp, body = h.post(t, "/gemini/v1beta/models/gemini-2.5-pro:generateContent", `{}`)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "gemini-2.5-pro") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	// An agent's own key in the URL is refused.
	resp, body = h.post(t, "/gemini/v1beta/models/gemini-2.5-flash:generateContent?key=agent-key", `{}`)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "no API key in the URL") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	// Other APIs, such as file uploads and tuning, are refused.
	resp, _ = h.post(t, "/gemini/v1beta/tunedModels", `{}`)
	if resp.StatusCode != http.StatusForbidden || up.calls() != 1 {
		t.Fatalf("status %d, upstream calls %d", resp.StatusCode, up.calls())
	}
}

func TestBedrockProvider(t *testing.T) {
	up := newUpstream(t, "application/json", `{"output":{},"usage":{"inputTokens":40,"outputTokens":12,"totalTokens":52}}`)
	h := newHarnessWithConfig(t, providerPolicy(), fmt.Sprintf(`
providers:
  bedrock:
    kind: bedrock
    url: %s
    aws: {region: eu-west-2}
`, up.URL), map[string]string{"AWS_ACCESS_KEY_ID": "AKID", "AWS_SECRET_ACCESS_KEY": "secret"})

	const model = "eu.anthropic.claude-sonnet-4-5-20250929-v1:0"
	resp, body := h.post(t, "/bedrock/model/"+model+"/converse", `{"messages":[]}`,
		"Authorization", "AWS4-HMAC-SHA256 agent", "X-Amz-Security-Token", "agent-token")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	got := up.requests[0]
	if got.URL.Path != "/model/"+model+"/converse" {
		t.Fatalf("upstream path %s", got.URL.Path)
	}
	if got.Header.Get("X-Amz-Security-Token") != "" {
		t.Fatal("the agent's session token reached Bedrock")
	}
	// The upstream sees a valid signature by the gateway's key.
	at, err := time.Parse("20060102T150405Z", got.Header.Get("X-Amz-Date"))
	if err != nil {
		t.Fatalf("X-Amz-Date: %v", err)
	}
	check, _ := http.NewRequest(got.Method, "http://"+got.Host+got.URL.RequestURI(), nil)
	signV4(check, []byte(up.bodies[0]), awsCredentials{AccessKeyID: "AKID", SecretAccessKey: "secret"}, "eu-west-2", "bedrock", at)
	if auth := got.Header.Get("Authorization"); auth != check.Header.Get("Authorization") ||
		!strings.Contains(auth, "Credential=AKID/") {
		t.Fatalf("Authorization = %q\n      want %q", auth, check.Header.Get("Authorization"))
	}
	h.waitUsed(t, 52)

	resp, body = h.post(t, "/bedrock/model/meta.llama3-70b-instruct-v1:0/converse", `{}`)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "llama3") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	resp, _ = h.post(t, "/bedrock/model-customization-jobs", `{}`)
	if resp.StatusCode != http.StatusForbidden || up.calls() != 1 {
		t.Fatalf("status %d, upstream calls %d", resp.StatusCode, up.calls())
	}
}

func TestAzureOpenAIProvider(t *testing.T) {
	up := newUpstream(t, "application/json", `{"usage":{"prompt_tokens":30,"completion_tokens":10}}`)
	h := newHarnessWithConfig(t, providerPolicy(), fmt.Sprintf(`
providers:
  azure:
    kind: azure-openai
    url: %s
    auth: {header: api-key, valueFromEnv: AZURE_OPENAI_KEY}
    deployments:
      gpt4o-prod: gpt-4o
      o3-research: o3
`, up.URL), map[string]string{"AZURE_OPENAI_KEY": "gateway-key"})

	resp, body := h.post(t, "/azure/openai/deployments/gpt4o-prod/chat/completions?api-version=2025-04-01-preview", `{"messages":[]}`,
		"api-key", "agent-key")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if k := up.requests[0].Header.Get("Api-Key"); k != "gateway-key" {
		t.Fatalf("api-key = %q", k)
	}
	h.waitUsed(t, 40)

	// The v1 API names the deployment as the model.
	resp, body = h.post(t, "/azure/openai/v1/chat/completions", `{"model":"gpt4o-prod","messages":[]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("v1: status %d: %s", resp.StatusCode, body)
	}
	// A deployment of a model the policy doesn't allow.
	resp, body = h.post(t, "/azure/openai/deployments/o3-research/chat/completions", `{}`)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "o3") || !strings.Contains(body, "allowlist") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	// A deployment the gateway doesn't know.
	resp, body = h.post(t, "/azure/openai/deployments/mystery/chat/completions", `{}`)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "mystery") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if up.calls() != 2 {
		t.Fatalf("upstream calls = %d", up.calls())
	}
}

func TestProviderConfigErrors(t *testing.T) {
	for name, yaml := range map[string]string{
		"unknown kind":           "providers:\n  x:\n    kind: vertex\n    url: https://x.example\n",
		"bedrock without region": "providers:\n  b:\n    kind: bedrock\n    url: https://vpce.example\n",
		"bedrock with auth":      "providers:\n  b:\n    kind: bedrock\n    url: https://bedrock-runtime.us-east-1.amazonaws.com\n    auth: {header: x, valueFromEnv: K}\n",
		"azure no deployments":   "providers:\n  a:\n    kind: azure-openai\n    url: https://a.example\n    auth: {header: api-key, valueFromEnv: K}\n",
		"azure two auths":        "providers:\n  a:\n    kind: azure-openai\n    url: https://a.example\n    auth: {header: api-key, valueFromEnv: K}\n    azure: {workloadIdentity: true}\n    deployments: {d: m}\n",
		"azure no auth":          "providers:\n  a:\n    kind: azure-openai\n    url: https://a.example\n    deployments: {d: m}\n",
		"deployments elsewhere":  "providers:\n  a:\n    url: https://a.example\n    deployments: {d: m}\n",
		"kind on mcp server":     "mcpServers:\n  m:\n    kind: gemini\n    url: https://m.example\n",
		"long mcp server name":   "mcpServers:\n  " + strings.Repeat("m", 64) + ":\n    url: https://m.example\n",
	} {
		if _, err := ParseConfig([]byte(yaml), func(string) string { return "v" }); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	cfg, err := ParseConfig([]byte("providers:\n  b:\n    kind: bedrock\n    url: https://bedrock-runtime.ap-southeast-2.amazonaws.com\n"), func(string) string { return "" })
	if err != nil || cfg.Providers["b"].region != "ap-southeast-2" {
		t.Fatalf("region from host: %v", err)
	}
}
