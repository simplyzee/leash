/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// AWS request signing (Signature Version 4) and credentials, for Amazon
// Bedrock. Written against the standard library so the gateway doesn't pull
// in the AWS SDK for one signature.

// awsCredentials are an access key, with a session token if temporary.
type awsCredentials struct {
	AccessKeyID, SecretAccessKey, SessionToken string
	// Expires is when temporary credentials stop working; zero for static keys.
	Expires time.Time
}

// signV4 signs req for service in region at t. The body must be given, since
// its hash is part of the signature. Only host, x-amz-date and, with a session
// token, x-amz-security-token are signed: other headers may change on the way.
func signV4(req *http.Request, body []byte, creds awsCredentials, region, service string, t time.Time) {
	t = t.UTC()
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	} else {
		req.Header.Del("X-Amz-Security-Token")
	}

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers := map[string]string{"host": host, "x-amz-date": amzDate}
	if creds.SessionToken != "" {
		headers["x-amz-security-token"] = creds.SessionToken
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + strings.TrimSpace(headers[k]) + "\n")
	}
	signed := strings.Join(names, ";")

	sum := sha256.Sum256(body)
	canonical := strings.Join([]string{
		req.Method,
		awsEscapePath(req.URL.EscapedPath()),
		awsCanonicalQuery(req.URL.Query()),
		canonHeaders.String(),
		signed,
		hex.EncodeToString(sum[:]),
	}, "\n")
	scope := day + "/" + region + "/" + service + "/aws4_request"
	creq := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(creq[:])

	key := hmacSHA256([]byte("AWS4"+creds.SecretAccessKey), day)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, service)
	key = hmacSHA256(key, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(key, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+creds.AccessKeyID+"/"+scope+
		", SignedHeaders="+signed+", Signature="+sig)
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// awsEscape is SigV4's URI encoding: everything but unreserved characters.
func awsEscape(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == '~' || (keepSlash && c == '/') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// awsEscapePath encodes the path as sent once more, as services other than
// S3 expect.
func awsEscapePath(p string) string {
	if p == "" {
		return "/"
	}
	return awsEscape(p, true)
}

func awsCanonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, awsEscape(k, false)+"="+awsEscape(v, false))
		}
	}
	return strings.Join(parts, "&")
}

// awsCredentialSource finds credentials the way the AWS SDKs do in a pod:
// static keys in the environment, EKS Pod Identity, or IRSA (a web identity
// token for STS). Temporary credentials are cached until five minutes before
// they expire.
type awsCredentialSource struct {
	getenv   func(string) string
	readFile func(string) ([]byte, error)
	client   *http.Client
	region   string
	now      func() time.Time

	mu     sync.Mutex
	cached awsCredentials
}

func newAWSCredentialSource(region string) *awsCredentialSource {
	return &awsCredentialSource{getenv: os.Getenv, readFile: os.ReadFile,
		client: &http.Client{Timeout: 15 * time.Second}, region: region, now: time.Now}
}

// configured reports whether the environment offers any AWS credentials.
func (s *awsCredentialSource) configured() bool {
	return s.getenv("AWS_ACCESS_KEY_ID") != "" || s.getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI") != "" ||
		(s.getenv("AWS_ROLE_ARN") != "" && s.getenv("AWS_WEB_IDENTITY_TOKEN_FILE") != "")
}

func (s *awsCredentialSource) get(ctx context.Context) (awsCredentials, error) {
	if id := s.getenv("AWS_ACCESS_KEY_ID"); id != "" {
		return awsCredentials{AccessKeyID: id, SecretAccessKey: s.getenv("AWS_SECRET_ACCESS_KEY"),
			SessionToken: s.getenv("AWS_SESSION_TOKEN")}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.cached; c.AccessKeyID != "" && s.now().Before(c.Expires.Add(-5*time.Minute)) {
		return c, nil
	}
	var c awsCredentials
	var err error
	switch {
	case s.getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI") != "":
		c, err = s.podIdentity(ctx)
	case s.getenv("AWS_ROLE_ARN") != "" && s.getenv("AWS_WEB_IDENTITY_TOKEN_FILE") != "":
		c, err = s.webIdentity(ctx)
	default:
		err = errors.New("no AWS credentials: set up IRSA or EKS Pod Identity for the gateway's ServiceAccount")
	}
	if err != nil {
		return awsCredentials{}, err
	}
	s.cached = c
	return c, nil
}

// podIdentity asks the EKS Pod Identity agent for credentials.
func (s *awsCredentialSource) podIdentity(ctx context.Context) (awsCredentials, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"), nil)
	if err != nil {
		return awsCredentials{}, err
	}
	if f := s.getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"); f != "" {
		tok, err := s.readFile(f)
		if err != nil {
			return awsCredentials{}, fmt.Errorf("reading the Pod Identity token: %w", err)
		}
		req.Header.Set("Authorization", strings.TrimSpace(string(tok)))
	} else if tok := s.getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN"); tok != "" {
		req.Header.Set("Authorization", tok)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return awsCredentials{}, fmt.Errorf("EKS Pod Identity: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return awsCredentials{}, fmt.Errorf("EKS Pod Identity: %s", resp.Status)
	}
	var out struct {
		AccessKeyID     string    `json:"AccessKeyId"`
		SecretAccessKey string    `json:"SecretAccessKey"`
		Token           string    `json:"Token"`
		Expiration      time.Time `json:"Expiration"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessKeyID == "" {
		return awsCredentials{}, errors.New("EKS Pod Identity: unexpected response")
	}
	return awsCredentials{AccessKeyID: out.AccessKeyID, SecretAccessKey: out.SecretAccessKey,
		SessionToken: out.Token, Expires: out.Expiration}, nil
}

// webIdentity exchanges the projected IRSA token for credentials with STS.
func (s *awsCredentialSource) webIdentity(ctx context.Context) (awsCredentials, error) {
	tok, err := s.readFile(s.getenv("AWS_WEB_IDENTITY_TOKEN_FILE"))
	if err != nil {
		return awsCredentials{}, fmt.Errorf("reading the web identity token: %w", err)
	}
	region := s.getenv("AWS_REGION")
	if region == "" {
		region = s.region
	}
	endpoint := s.getenv("AWS_ENDPOINT_URL_STS")
	if endpoint == "" {
		endpoint = "https://sts." + region + ".amazonaws.com/"
	}
	form := url.Values{
		"Action":           {"AssumeRoleWithWebIdentity"},
		"Version":          {"2011-06-15"},
		"RoleArn":          {s.getenv("AWS_ROLE_ARN")},
		"RoleSessionName":  {"leash-gateway"},
		"WebIdentityToken": {strings.TrimSpace(string(tok))},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return awsCredentials{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return awsCredentials{}, fmt.Errorf("STS AssumeRoleWithWebIdentity: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return awsCredentials{}, fmt.Errorf("STS AssumeRoleWithWebIdentity: %s", resp.Status)
	}
	var out struct {
		Creds struct {
			AccessKeyID     string    `xml:"AccessKeyId"`
			SecretAccessKey string    `xml:"SecretAccessKey"`
			SessionToken    string    `xml:"SessionToken"`
			Expiration      time.Time `xml:"Expiration"`
		} `xml:"AssumeRoleWithWebIdentityResult>Credentials"`
	}
	if err := xml.Unmarshal(body, &out); err != nil || out.Creds.AccessKeyID == "" {
		return awsCredentials{}, errors.New("STS AssumeRoleWithWebIdentity: unexpected response")
	}
	return awsCredentials{AccessKeyID: out.Creds.AccessKeyID, SecretAccessKey: out.Creds.SecretAccessKey,
		SessionToken: out.Creds.SessionToken, Expires: out.Creds.Expiration}, nil
}

// sigV4Transport signs each request with the gateway's AWS credentials.
type sigV4Transport struct {
	base    http.RoundTripper
	creds   *awsCredentialSource
	region  string
	service string
	now     func() time.Time
}

func (t *sigV4Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	creds, err := t.creds.get(req.Context())
	if err != nil {
		return nil, err
	}
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		body, err = io.ReadAll(io.LimitReader(req.Body, maxRequestBody+1))
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	out := req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	now := time.Now
	if t.now != nil {
		now = t.now
	}
	signV4(out, body, creds, t.region, t.service, now())
	return t.base.RoundTrip(out)
}
