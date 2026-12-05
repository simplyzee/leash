/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var vectorCreds = awsCredentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}

// Test vectors from the AWS SigV4 test suite (get-vanilla, post-vanilla,
// get-vanilla-query-order-key-case).
func TestSignV4Vectors(t *testing.T) {
	at := time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	for _, tc := range []struct {
		method, url, sig string
	}{
		{"GET", "https://example.amazonaws.com/", "5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"},
		{"POST", "https://example.amazonaws.com/", "5da7c1a2acd57cee7505fc6676e4e544621c30862966e37dddb68e92efbe5d6b"},
		{"GET", "https://example.amazonaws.com/?Param2=value2&Param1=value1", "b97d918cfa904a5beff61c982a1b6f458b799221646efd99d3219ec94cdf2500"},
	} {
		req, _ := http.NewRequest(tc.method, tc.url, nil)
		signV4(req, nil, vectorCreds, "us-east-1", "service", at)
		want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + tc.sig
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("%s %s:\n got %s\nwant %s", tc.method, tc.url, got, want)
		}
		if req.Header.Get("X-Amz-Date") != "20150830T123600Z" {
			t.Errorf("X-Amz-Date = %q", req.Header.Get("X-Amz-Date"))
		}
	}
}

func TestSignV4SessionTokenAndPath(t *testing.T) {
	req, _ := http.NewRequest("POST", "https://bedrock-runtime.us-east-1.amazonaws.com/model/us.anthropic.claude-sonnet-4-5-v1:0/converse", nil)
	creds := vectorCreds
	creds.SessionToken = "session"
	signV4(req, []byte(`{}`), creds, "us-east-1", "bedrock", time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	if !strings.Contains(req.Header.Get("Authorization"), "SignedHeaders=host;x-amz-date;x-amz-security-token,") {
		t.Fatalf("Authorization = %q", req.Header.Get("Authorization"))
	}
	if req.Header.Get("X-Amz-Security-Token") != "session" {
		t.Fatal("session token header missing")
	}
	if got := awsEscapePath(req.URL.EscapedPath()); got != "/model/us.anthropic.claude-sonnet-4-5-v1%3A0/converse" {
		t.Fatalf("canonical path = %q", got)
	}
}

func fakeEnv(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestAWSCredentialsFromEnv(t *testing.T) {
	s := newAWSCredentialSource("us-east-1")
	s.getenv = fakeEnv(map[string]string{"AWS_ACCESS_KEY_ID": "AK", "AWS_SECRET_ACCESS_KEY": "SK", "AWS_SESSION_TOKEN": "ST"})
	c, err := s.get(context.Background())
	if err != nil || c.AccessKeyID != "AK" || c.SecretAccessKey != "SK" || c.SessionToken != "ST" {
		t.Fatalf("creds = %+v, %v", c, err)
	}
}

func TestAWSCredentialsPodIdentity(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "pod-token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, `{"AccessKeyId":"AK","SecretAccessKey":"SK","Token":"ST","Expiration":"2026-12-05T13:00:00Z"}`)
	}))
	defer srv.Close()
	s := newAWSCredentialSource("us-east-1")
	s.getenv = fakeEnv(map[string]string{"AWS_CONTAINER_CREDENTIALS_FULL_URI": srv.URL, "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": "/tok"})
	s.readFile = func(string) ([]byte, error) { return []byte("pod-token\n"), nil }
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	for i := 0; i < 2; i++ {
		c, err := s.get(context.Background())
		if err != nil || c.AccessKeyID != "AK" || c.SessionToken != "ST" {
			t.Fatalf("creds = %+v, %v", c, err)
		}
	}
	if calls != 1 {
		t.Fatalf("fetched %d times, want 1 (cached)", calls)
	}
	now = now.Add(56 * time.Minute) // within five minutes of expiry
	if _, err := s.get(context.Background()); err != nil || calls != 2 {
		t.Fatalf("refresh: calls = %d, %v", calls, err)
	}
}

func TestAWSCredentialsWebIdentity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("Action") != "AssumeRoleWithWebIdentity" || r.Form.Get("RoleArn") != "arn:aws:iam::1:role/leash" ||
			r.Form.Get("WebIdentityToken") != "jwt" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleWithWebIdentityResult><Credentials>
    <AccessKeyId>AK</AccessKeyId><SecretAccessKey>SK</SecretAccessKey>
    <SessionToken>ST</SessionToken><Expiration>2026-12-05T13:00:00Z</Expiration>
  </Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`)
	}))
	defer srv.Close()
	s := newAWSCredentialSource("us-east-1")
	s.getenv = fakeEnv(map[string]string{"AWS_ROLE_ARN": "arn:aws:iam::1:role/leash",
		"AWS_WEB_IDENTITY_TOKEN_FILE": "/tok", "AWS_ENDPOINT_URL_STS": srv.URL})
	s.readFile = func(string) ([]byte, error) { return []byte("jwt"), nil }
	c, err := s.get(context.Background())
	if err != nil || c.AccessKeyID != "AK" || c.SessionToken != "ST" || c.Expires.IsZero() {
		t.Fatalf("creds = %+v, %v", c, err)
	}
}

func TestAWSCredentialsNone(t *testing.T) {
	s := newAWSCredentialSource("us-east-1")
	s.getenv = fakeEnv(nil)
	if s.configured() {
		t.Fatal("configured with an empty environment")
	}
	if _, err := s.get(context.Background()); err == nil {
		t.Fatal("no error without credentials")
	}
}
