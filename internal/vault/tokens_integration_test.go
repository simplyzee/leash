//go:build integration

/*
Copyright 2026 simplyzee.
*/

package vault

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	vaultapi "github.com/hashicorp/vault/api"
)

// TestJWTRoleAndTokenRevocation logs in with a pod-bound token through a
// role from PutJWTRole, then finds and revokes the token by its pod.
func TestJWTRoleAndTokenRevocation(t *testing.T) {
	addr, token := os.Getenv("VAULT_ADDR"), os.Getenv("VAULT_TOKEN")
	if addr == "" || token == "" {
		t.Skip("VAULT_ADDR and VAULT_TOKEN not set")
	}
	ctx := context.Background()
	c, err := NewWithToken(addr, token)
	if err != nil {
		t.Fatal(err)
	}
	const mount, issuer = "jwt-test", "https://kubernetes.default.svc.cluster.local"
	err = c.API().Sys().EnableAuthWithOptionsWithContext(ctx, mount, &vaultapi.EnableAuthOptions{Type: "jwt"})
	if err != nil && !strings.Contains(err.Error(), "path is already in use") {
		t.Fatalf("enabling jwt auth: %v", err)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pub := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	if _, err := c.write(ctx, "auth/"+mount+"/config", map[string]interface{}{
		"jwt_validation_pubkeys": []string{pub}, "bound_issuer": issuer,
	}); err != nil {
		t.Fatal(err)
	}

	const name = "leash.agents.claude"
	if err := c.PutPolicy(ctx, name, "path \"secret/data/agents/claude\" {\n  capabilities = [\"read\"]\n}\n"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.DeletePolicy(ctx, name) })
	if err := c.PutJWTRole(ctx, mount, name, JWTRole{
		Subject: "system:serviceaccount:agents:claude", Audience: "vault",
		Policies: []string{name}, TTL: 10 * time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.DeleteAuthRole(ctx, mount, name) })

	now := time.Now()
	claims := map[string]interface{}{
		"iss": issuer, "aud": []string{"vault"}, "sub": "system:serviceaccount:agents:claude",
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(10 * time.Minute).Unix(),
		"kubernetes.io": map[string]interface{}{
			"namespace":      "agents",
			"pod":            map[string]string{"name": "claude-0", "uid": "pod-uid-1"},
			"serviceaccount": map[string]string{"name": "claude", "uid": "sa-uid"},
		},
	}
	login := func(claims map[string]interface{}) (*vaultapi.Secret, error) {
		anon, err := NewWithToken(addr, "")
		if err != nil {
			t.Fatal(err)
		}
		anon.API().ClearToken()
		return anon.API().Logical().WriteWithContext(ctx, "auth/"+mount+"/login",
			map[string]interface{}{"role": name, "jwt": signRS256(t, key, claims)})
	}

	s, err := login(claims)
	if err != nil || s == nil || s.Auth == nil {
		t.Fatalf("login: %v %v", s, err)
	}
	accessor := s.Auth.Accessor

	// A token without a pod is refused.
	noPod := map[string]interface{}{}
	for k, v := range claims {
		noPod[k] = v
	}
	noPod["kubernetes.io"] = map[string]interface{}{"namespace": "agents"}
	if _, err := login(noPod); err == nil {
		t.Fatal("a token without a pod logged in")
	}

	accessors, err := c.ListAccessors(ctx)
	if err != nil || !slices.Contains(accessors, accessor) {
		t.Fatalf("ListAccessors = %v, %v; want %s", accessors, err, accessor)
	}
	info, err := c.LookupAccessor(ctx, accessor)
	if err != nil {
		t.Fatal(err)
	}
	if info.Meta["role"] != name || info.Meta[MetaPodUID] != "pod-uid-1" || info.Meta[MetaPodName] != "claude-0" {
		t.Fatalf("meta = %v", info.Meta)
	}
	if d := time.Since(info.Created); d < -time.Minute || d > time.Minute {
		t.Fatalf("created = %v", info.Created)
	}

	if err := c.RevokeAccessor(ctx, accessor); err != nil {
		t.Fatal(err)
	}
	if _, err := c.LookupAccessor(ctx, accessor); err != ErrTokenGone {
		t.Fatalf("after revoke: %v, want ErrTokenGone", err)
	}
	if err := c.RevokeAccessor(ctx, accessor); err != nil {
		t.Fatalf("revoking twice: %v", err)
	}
}

func signRS256(t *testing.T, key *rsa.PrivateKey, claims map[string]interface{}) string {
	t.Helper()
	enc := func(v interface{}) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	unsigned := enc(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)
}
