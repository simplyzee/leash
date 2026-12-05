/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// azureScope is the Entra ID scope for Azure OpenAI.
const azureScope = "https://cognitiveservices.azure.com/.default"

// entraTokenSource gets Entra ID access tokens with Azure Workload Identity:
// the federated ServiceAccount token the webhook mounts is exchanged for an
// access token, which is cached until five minutes before it expires.
type entraTokenSource struct {
	getenv   func(string) string
	readFile func(string) ([]byte, error)
	client   *http.Client
	now      func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

func newEntraTokenSource() *entraTokenSource {
	return &entraTokenSource{getenv: os.Getenv, readFile: os.ReadFile,
		client: &http.Client{Timeout: 15 * time.Second}, now: time.Now}
}

func (s *entraTokenSource) configured() bool {
	return s.getenv("AZURE_CLIENT_ID") != "" && s.getenv("AZURE_TENANT_ID") != "" && s.getenv("AZURE_FEDERATED_TOKEN_FILE") != ""
}

func (s *entraTokenSource) get(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && s.now().Before(s.expires.Add(-5*time.Minute)) {
		return s.token, nil
	}
	if !s.configured() {
		return "", errors.New("no Azure workload identity: AZURE_CLIENT_ID, AZURE_TENANT_ID and AZURE_FEDERATED_TOKEN_FILE must be set")
	}
	assertion, err := s.readFile(s.getenv("AZURE_FEDERATED_TOKEN_FILE"))
	if err != nil {
		return "", fmt.Errorf("reading the federated token: %w", err)
	}
	authority := s.getenv("AZURE_AUTHORITY_HOST")
	if authority == "" {
		authority = "https://login.microsoftonline.com/"
	}
	endpoint := strings.TrimSuffix(authority, "/") + "/" + url.PathEscape(s.getenv("AZURE_TENANT_ID")) + "/oauth2/v2.0/token"
	form := url.Values{
		"grant_type":            {"client_credentials"},
		"client_id":             {s.getenv("AZURE_CLIENT_ID")},
		"scope":                 {azureScope},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {strings.TrimSpace(string(assertion))},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("Entra ID token: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Entra ID token: %s", resp.Status)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", errors.New("Entra ID token: unexpected response")
	}
	s.token = out.AccessToken
	s.expires = s.now().Add(time.Duration(out.ExpiresIn) * time.Second)
	return s.token, nil
}

// bearerTransport adds an Entra ID access token to each request.
type bearerTransport struct {
	base   http.RoundTripper
	tokens *entraTokenSource
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := t.tokens.get(req.Context())
	if err != nil {
		return nil, err
	}
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", "Bearer "+tok)
	return t.base.RoundTrip(out)
}
