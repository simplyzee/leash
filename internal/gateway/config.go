/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/simplyzee/leash/internal/money"
)

var upstreamNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// Config is the gateway's registry of model providers and MCP servers. Agents
// reach them at /<provider>/... and /mcp/<server>/...
type Config struct {
	Providers  map[string]*Upstream `json:"providers"`
	MCPServers map[string]*Upstream `json:"mcpServers"`
}

// Upstream is one model provider or MCP server.
type Upstream struct {
	// URL requests are forwarded to, for example https://api.anthropic.com.
	URL string `json:"url"`
	// Kind of model API: empty for Anthropic and OpenAI-compatible APIs, or
	// gemini, bedrock or azure-openai. See the Kind constants.
	Kind string `json:"kind,omitempty"`
	// Deployments, for azure-openai: each deployment name and its model.
	Deployments map[string]string `json:"deployments,omitempty"`
	// AWS, for bedrock.
	AWS *AWSConfig `json:"aws,omitempty"`
	// Azure, for azure-openai.
	Azure *AzureConfig `json:"azure,omitempty"`
	// Auth, if set, makes the gateway add the credential itself, replacing any
	// the agent sent. Agents then never hold the key.
	Auth *UpstreamAuth `json:"auth,omitempty"`
	// Prices, for model providers: US dollars per million tokens, by model
	// name or glob. They're used for cost budgets and cost metrics. Leash
	// ships none: set what you pay.
	Prices map[string]Price `json:"prices,omitempty"`
	// Endpoints, for model providers: the requests agents may send, as
	// "METHOD /path", where the path may use * for one segment. Unset means
	// DefaultEndpoints, the inference APIs. Everything else the provider's API
	// offers (files, batches, fine-tuning, admin) is refused, because it
	// would use the shared key outside the model allowlist and budgets.
	Endpoints []string `json:"endpoints,omitempty"`

	target    *url.URL
	authValue string
	region    string
	awsCreds  *awsCredentialSource
	entra     *entraTokenSource
}

var endpointMethodRE = regexp.MustCompile(`^[A-Z]+$`)

// DefaultEndpoints are the provider requests agents may send when a provider
// of the default kind doesn't list its own: Anthropic's and OpenAI's
// inference APIs. Other kinds have their own defaults.
var DefaultEndpoints = []string{
	"POST /v1/messages",
	"POST /v1/messages/count_tokens",
	"POST /v1/chat/completions",
	"POST /v1/completions",
	"POST /v1/responses",
	"POST /v1/embeddings",
	"GET /v1/models",
	"GET /v1/models/*",
}

// EndpointAllowed reports whether agents may send this request to a model
// provider. p is the path after the provider's name.
func (u *Upstream) EndpointAllowed(method, p string) bool {
	endpoints := u.Endpoints
	if endpoints == nil {
		endpoints = u.defaultEndpoints()
	}
	for _, e := range endpoints {
		m, pat, _ := strings.Cut(e, " ")
		if m != method {
			continue
		}
		if ok, _ := path.Match(pat, p); ok {
			return true
		}
	}
	return false
}

// Price is what a model costs, in US dollars per million tokens.
type Price struct {
	Input  float64 `json:"input"`
	Output float64 `json:"output"`
	// CacheRead and CacheWrite price cached input tokens (Anthropic prompt
	// caching). They default to Input.
	CacheRead  *float64 `json:"cacheRead,omitempty"`
	CacheWrite *float64 `json:"cacheWrite,omitempty"`
}

// Cost is what usage costs at this price.
func (p Price) Cost(u Usage) money.Micros {
	cacheRead, cacheWrite := p.Input, p.Input
	if p.CacheRead != nil {
		cacheRead = *p.CacheRead
	}
	if p.CacheWrite != nil {
		cacheWrite = *p.CacheWrite
	}
	uncached := u.Input - u.CacheRead - u.CacheWrite
	return money.Sum(money.PerMillion(uncached, p.Input), money.PerMillion(u.CacheRead, cacheRead),
		money.PerMillion(u.CacheWrite, cacheWrite), money.PerMillion(u.Output, p.Output))
}

// PriceFor returns the price for a model: an exact entry, or else the longest
// glob that matches.
func (u *Upstream) PriceFor(model string) (Price, bool) {
	if u == nil || model == "" {
		return Price{}, false
	}
	if p, ok := u.Prices[model]; ok {
		return p, true
	}
	best, found := "", false
	for pat := range u.Prices {
		if ok, _ := path.Match(pat, model); ok && (!found || len(pat) > len(best) || (len(pat) == len(best) && pat < best)) {
			best, found = pat, true
		}
	}
	return u.Prices[best], found
}

// UpstreamAuth injects a credential header.
type UpstreamAuth struct {
	// Header to set, for example x-api-key or Authorization.
	Header string `json:"header"`
	// Prefix before the value, for example "Bearer ".
	Prefix string `json:"prefix,omitempty"`
	// ValueFromEnv names the environment variable holding the credential.
	ValueFromEnv string `json:"valueFromEnv"`
}

// LoadConfig reads a YAML config file.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfig(data, os.Getenv)
}

// ParseConfig parses and validates a YAML config, reading credentials with getenv.
func ParseConfig(data []byte, getenv func(string) string) (*Config, error) {
	cfg := &Config{}
	if err := yaml.UnmarshalStrict(data, cfg); err != nil {
		return nil, fmt.Errorf("parsing gateway config: %w", err)
	}
	if cfg.Providers == nil {
		cfg.Providers = map[string]*Upstream{}
	}
	if cfg.MCPServers == nil {
		cfg.MCPServers = map[string]*Upstream{}
	}
	var errs []error
	for _, kind := range []struct {
		name string
		m    map[string]*Upstream
	}{{"providers", cfg.Providers}, {"mcpServers", cfg.MCPServers}} {
		names := make([]string, 0, len(kind.m))
		for n := range kind.m {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			if kind.name == "mcpServers" && len(name) > 63 {
				errs = append(errs, fmt.Errorf("%s.%s: names are at most 63 characters, as in AgentPolicy", kind.name, name))
				continue
			}
			if u := kind.m[name]; kind.name == "mcpServers" && u != nil &&
				(u.Kind != "" || u.Deployments != nil || u.AWS != nil || u.Azure != nil) {
				errs = append(errs, fmt.Errorf("%s.%s: kind, deployments, aws and azure are for model providers", kind.name, name))
				continue
			}
			if err := kind.m[name].resolve(getenv); err != nil {
				errs = append(errs, fmt.Errorf("%s.%s: %w", kind.name, name, err))
			}
			if !upstreamNameRE.MatchString(name) {
				errs = append(errs, fmt.Errorf("%s.%s: names must be lowercase letters, digits and dashes", kind.name, name))
			}
		}
	}
	if _, clash := cfg.Providers["mcp"]; clash {
		errs = append(errs, errors.New(`providers.mcp: "mcp" is reserved for MCP servers`))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (u *Upstream) resolve(getenv func(string) string) error {
	if u == nil {
		return errors.New("empty entry")
	}
	t, err := url.Parse(u.URL)
	if err != nil {
		return fmt.Errorf("url: %w", err)
	}
	if (t.Scheme != "http" && t.Scheme != "https") || t.Host == "" {
		return fmt.Errorf("url %q must be an absolute http(s) URL", u.URL)
	}
	u.target = t
	for _, e := range u.Endpoints {
		m, pat, ok := strings.Cut(e, " ")
		_, err := path.Match(pat, "")
		if !ok || err != nil || !endpointMethodRE.MatchString(m) || !strings.HasPrefix(pat, "/") {
			return fmt.Errorf("endpoints: %q must be \"METHOD /path\", for example \"POST /v1/messages\"", e)
		}
	}
	for pat, p := range u.Prices {
		if _, err := path.Match(pat, ""); err != nil {
			return fmt.Errorf("prices[%q]: %w", pat, err)
		}
		for _, v := range []*float64{&p.Input, &p.Output, p.CacheRead, p.CacheWrite} {
			if v != nil && !(*v >= 0 && *v < 1e9) { // also rejects NaN and infinity
				return fmt.Errorf("prices[%q]: prices must be between 0 and 1,000,000,000 dollars per million tokens", pat)
			}
		}
	}
	if u.Auth != nil {
		if u.Auth.Header == "" || u.Auth.ValueFromEnv == "" {
			return errors.New("auth needs header and valueFromEnv")
		}
		if u.authValue = getenv(u.Auth.ValueFromEnv); u.authValue == "" {
			return fmt.Errorf("auth: environment variable %s is empty", u.Auth.ValueFromEnv)
		}
	}
	return u.resolveKind(getenv)
}
