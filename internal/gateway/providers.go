/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Provider kinds. The default kind covers Anthropic's and OpenAI's APIs, and
// anything compatible with either: the model is named in the request body.
const (
	KindDefault     = ""
	KindGemini      = "gemini"       // Google Gemini API: the model is in the path
	KindBedrock     = "bedrock"      // Amazon Bedrock Runtime: SigV4-signed, the model is in the path
	KindAzureOpenAI = "azure-openai" // Azure OpenAI: deployments map to models
)

// AWSConfig configures a Bedrock provider.
type AWSConfig struct {
	// Region to sign requests for. Defaults to the region in the URL's host,
	// such as us-east-1 in bedrock-runtime.us-east-1.amazonaws.com.
	Region string `json:"region,omitempty"`
}

// AzureConfig configures an Azure OpenAI provider.
type AzureConfig struct {
	// WorkloadIdentity authenticates with Entra ID through Azure Workload
	// Identity, in place of an api-key.
	WorkloadIdentity bool `json:"workloadIdentity,omitempty"`
}

var (
	geminiDefaultEndpoints = func() []string {
		var e []string
		for _, v := range []string{"v1beta", "v1"} {
			for _, m := range []string{"generateContent", "streamGenerateContent", "countTokens", "embedContent", "batchEmbedContents"} {
				e = append(e, "POST /"+v+"/models/*:"+m)
			}
			e = append(e, "GET /"+v+"/models", "GET /"+v+"/models/*")
		}
		return e
	}()
	bedrockDefaultEndpoints = []string{
		"POST /model/*/converse",
		"POST /model/*/converse-stream",
		"POST /model/*/invoke",
		"POST /model/*/invoke-with-response-stream",
	}
	azureDefaultEndpoints = []string{
		"POST /openai/deployments/*/chat/completions",
		"POST /openai/deployments/*/completions",
		"POST /openai/deployments/*/embeddings",
		"POST /openai/responses",
		"POST /openai/v1/chat/completions",
		"POST /openai/v1/completions",
		"POST /openai/v1/responses",
		"POST /openai/v1/embeddings",
	}
)

// defaultEndpoints are the requests agents may send when a provider lists
// none: its inference APIs.
func (u *Upstream) defaultEndpoints() []string {
	switch u.Kind {
	case KindGemini:
		return geminiDefaultEndpoints
	case KindBedrock:
		return bedrockDefaultEndpoints
	case KindAzureOpenAI:
		return azureDefaultEndpoints
	}
	return DefaultEndpoints
}

var bedrockHostRE = regexp.MustCompile(`^bedrock-runtime(?:-fips)?\.([a-z0-9-]+)\.amazonaws\.com(?:\.cn)?$`)

// resolveKind checks the kind-specific settings.
func (u *Upstream) resolveKind(getenv func(string) string) error {
	switch u.Kind {
	case KindDefault, KindGemini:
		if u.AWS != nil || u.Azure != nil || u.Deployments != nil {
			return fmt.Errorf("aws, azure and deployments are for kinds %s and %s", KindBedrock, KindAzureOpenAI)
		}
	case KindBedrock:
		if u.Auth != nil {
			return errors.New("bedrock providers sign requests with the gateway's AWS credentials; remove auth")
		}
		if u.Azure != nil || u.Deployments != nil {
			return errors.New("azure and deployments are for kind azure-openai")
		}
		region := ""
		if u.AWS != nil {
			region = u.AWS.Region
		}
		if region == "" {
			if m := bedrockHostRE.FindStringSubmatch(u.target.Hostname()); m != nil {
				region = m[1]
			}
		}
		if region == "" {
			return errors.New("aws.region is needed when the URL isn't bedrock-runtime.<region>.amazonaws.com")
		}
		u.region = region
		u.awsCreds = newAWSCredentialSource(region)
		u.awsCreds.getenv = getenv
	case KindAzureOpenAI:
		if u.AWS != nil {
			return errors.New("aws is for kind bedrock")
		}
		if len(u.Deployments) == 0 {
			return errors.New("deployments must map each Azure deployment name to its model")
		}
		for d, m := range u.Deployments {
			if d == "" || m == "" || strings.Contains(d, "/") {
				return fmt.Errorf("deployments[%q]: a deployment name and a model are needed", d)
			}
		}
		wi := u.Azure != nil && u.Azure.WorkloadIdentity
		if wi == (u.Auth != nil) {
			return errors.New("set exactly one of auth (an api-key header) and azure.workloadIdentity")
		}
		if wi {
			u.entra = newEntraTokenSource()
			u.entra.getenv = getenv
		}
	default:
		return fmt.Errorf("kind %q is not one of gemini, bedrock, azure-openai (or empty, for Anthropic and OpenAI-compatible APIs)", u.Kind)
	}
	return nil
}

// segmentAfter returns the path segment after prefix, if p starts with it.
func segmentAfter(p, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(p, prefix)
	if !ok {
		return "", false
	}
	seg, _, _ := strings.Cut(rest, "/")
	return seg, seg != ""
}

// modelFor finds the model a request uses: in the path for Gemini and
// Bedrock, through the deployment for Azure OpenAI, and in the body
// otherwise. It returns a reason to refuse the request, if any.
func (u *Upstream) modelFor(provider, p string, body []byte, bodyModel string) (model, reason string) {
	switch u.Kind {
	case KindGemini:
		if seg, ok := segmentAfter(p, "/v1beta/models/"); ok {
			model, _, _ = strings.Cut(seg, ":")
		} else if seg, ok := segmentAfter(p, "/v1/models/"); ok {
			model, _, _ = strings.Cut(seg, ":")
		}
		return model, ""
	case KindBedrock:
		model, _ = segmentAfter(p, "/model/")
		return model, ""
	case KindAzureOpenAI:
		dep, ok := segmentAfter(p, "/openai/deployments/")
		if !ok {
			dep = bodyModel // the v1 and responses APIs name the deployment as the model
		}
		if dep == "" {
			return "", ""
		}
		model, ok = u.Deployments[dep]
		if !ok {
			return "", fmt.Sprintf("deployment %q is not one the gateway knows for provider %q", dep, provider)
		}
		return model, ""
	}
	return bodyModel, ""
}

// agentProblem refuses requests that would carry the agent's own credentials
// past the gateway: a Gemini key in the query string.
func (u *Upstream) agentProblem(r *http.Request) string {
	if u.Kind == KindGemini && r.URL.Query().Has("key") {
		return "send no API key in the URL: the gateway adds its own"
	}
	return ""
}

// managesCredentials reports whether the gateway authenticates to the
// upstream itself, so any credentials the agent sent are dropped.
func (u *Upstream) managesCredentials() bool {
	return u.Auth != nil || u.Kind == KindBedrock || u.entra != nil
}

// credentialHeaders are the headers providers read credentials from.
var credentialHeaders = []string{"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key", "Proxy-Authorization"}

func stripCredentials(h http.Header) {
	for _, k := range credentialHeaders {
		h.Del(k)
	}
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-amz-") {
			h.Del(k)
		}
	}
}

// transportFor adds the provider's request signing or tokens, then tracing.
func (s *Server) transportFor(up *Upstream) http.RoundTripper {
	base := s.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	switch {
	case up.Kind == KindBedrock:
		base = &sigV4Transport{base: base, creds: up.awsCreds, region: up.region, service: "bedrock"}
	case up.entra != nil:
		base = &bearerTransport{base: base, tokens: up.entra}
	}
	return tracingTransport{base: base}
}
