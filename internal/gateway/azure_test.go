/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestEntraToken(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = r.ParseForm()
		if r.URL.Path != "/tenant-1/oauth2/v2.0/token" || r.Form.Get("client_id") != "client-1" ||
			r.Form.Get("client_assertion") != "federated" || r.Form.Get("scope") != azureScope {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600}`)
	}))
	defer srv.Close()
	s := newEntraTokenSource()
	s.getenv = fakeEnv(map[string]string{"AZURE_CLIENT_ID": "client-1", "AZURE_TENANT_ID": "tenant-1",
		"AZURE_FEDERATED_TOKEN_FILE": "/tok", "AZURE_AUTHORITY_HOST": srv.URL + "/"})
	s.readFile = func(string) ([]byte, error) { return []byte("federated\n"), nil }
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	for i := 0; i < 2; i++ {
		if tok, err := s.get(context.Background()); err != nil || tok != "tok" {
			t.Fatalf("token = %q, %v", tok, err)
		}
	}
	if calls != 1 {
		t.Fatalf("fetched %d times, want 1", calls)
	}
	now = now.Add(56 * time.Minute)
	if _, err := s.get(context.Background()); err != nil || calls != 2 {
		t.Fatalf("refresh: calls = %d, %v", calls, err)
	}

	// The transport sets the header, replacing any the agent sent.
	var got string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	defer up.Close()
	req, _ := http.NewRequest(http.MethodPost, up.URL, nil)
	req.Header.Set("Authorization", "Bearer agent")
	resp, err := (&bearerTransport{base: http.DefaultTransport, tokens: s}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got != "Bearer tok" {
		t.Fatalf("Authorization = %q", got)
	}
}
