//go:build integration

/*
Copyright 2026 simplyzee.
*/

package vault

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	vaultapi "github.com/hashicorp/vault/api"
)

// Run against a Vault dev server:
//
//	vault server -dev -dev-root-token-id=root &
//	VAULT_ADDR=http://127.0.0.1:8200 VAULT_TOKEN=root go test -tags integration ./internal/vault/...
func TestAgainstVault(t *testing.T) {
	addr, token := os.Getenv("VAULT_ADDR"), os.Getenv("VAULT_TOKEN")
	if addr == "" || token == "" {
		t.Skip("VAULT_ADDR and VAULT_TOKEN not set")
	}
	ctx := context.Background()
	c, err := NewWithToken(addr, token)
	if err != nil {
		t.Fatal(err)
	}

	err = c.API().Sys().EnableAuthWithOptionsWithContext(ctx, "kubernetes", &vaultapi.EnableAuthOptions{Type: "kubernetes"})
	if err != nil && !strings.Contains(err.Error(), "path is already in use") {
		t.Fatalf("enabling kubernetes auth: %v", err)
	}

	const name = "leash.agents.claude"

	// Policy
	rules := "path \"secret/data/agents/claude\" {\n  capabilities = [\"read\"]\n}\n"
	if err := c.PutPolicy(ctx, name, rules); err != nil {
		t.Fatal(err)
	}
	s, err := c.read(ctx, "sys/policies/acl/"+name)
	if err != nil || !strings.Contains(stringField(s, "policy"), "secret/data/agents/claude") {
		t.Fatalf("policy not stored: %v %v", s, err)
	}

	// Role
	if err := c.PutKubernetesRole(ctx, "kubernetes", name, KubernetesRole{
		ServiceAccountNames: []string{"claude"},
		Namespaces:          []string{"agents"},
		Policies:            []string{name},
		TTL:                 15 * time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	s, err = c.read(ctx, "auth/kubernetes/role/"+name)
	if err != nil || s == nil {
		t.Fatalf("role not stored: %v", err)
	}
	if got := stringField(s, "alias_name_source"); got != "serviceaccount_name" {
		t.Fatalf("alias_name_source = %q", got)
	}

	// Entity: created once, then found again through its alias.
	e1, err := c.EnsureEntity(ctx, name, "kubernetes", "agents/claude", map[string]string{"leash_namespace": "agents"})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := c.EnsureEntity(ctx, name, "kubernetes", "agents/claude", nil)
	if err != nil {
		t.Fatal(err)
	}
	if e1.ID == "" || e1.ID != e2.ID || !e1.Created || !e2.Created {
		t.Fatalf("EnsureEntity not idempotent: %+v %+v", e1, e2)
	}

	// Kill switch
	if err := c.SetEntityDisabled(ctx, e1.ID, true); err != nil {
		t.Fatal(err)
	}
	s, err = c.read(ctx, "identity/entity/id/"+e1.ID)
	if err != nil || s == nil || s.Data["disabled"] != true {
		t.Fatalf("entity not disabled: %v %v", s, err)
	}

	// Cleanup
	if err := c.DeleteEntity(ctx, e1.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteAuthRole(ctx, "kubernetes", name); err != nil {
		t.Fatal(err)
	}
	if err := c.DeletePolicy(ctx, name); err != nil {
		t.Fatal(err)
	}
	if s, _ := c.read(ctx, "identity/entity/id/"+e1.ID); s != nil {
		t.Fatal("entity still exists after delete")
	}
}

func TestRevokePrefixAgainstVault(t *testing.T) {
	addr, token := os.Getenv("VAULT_ADDR"), os.Getenv("VAULT_TOKEN")
	if addr == "" || token == "" {
		t.Skip("VAULT_ADDR and VAULT_TOKEN not set")
	}
	ctx := context.Background()
	c, err := NewWithToken(addr, token)
	if err != nil {
		t.Fatal(err)
	}
	// The SSH engine's one-time passwords are leased dynamic credentials that
	// need nothing outside Vault.
	err = c.API().Sys().MountWithContext(ctx, "ssh-leash", &vaultapi.MountInput{Type: "ssh"})
	if err != nil && !strings.Contains(err.Error(), "path is already in use") {
		t.Fatalf("mounting ssh: %v", err)
	}
	if _, err := c.write(ctx, "ssh-leash/roles/claude-agent", map[string]interface{}{
		"key_type": "otp", "default_user": "agent", "cidr_list": "10.0.0.0/8",
	}); err != nil {
		t.Fatal(err)
	}
	issue := func() string {
		s, err := c.write(ctx, "ssh-leash/creds/claude-agent", map[string]interface{}{"ip": "10.0.0.1"})
		if err != nil || s == nil || s.LeaseID == "" {
			t.Fatalf("issuing credentials: %v %v", s, err)
		}
		return s.LeaseID
	}
	alive := func(lease string) bool {
		_, err := c.write(ctx, "sys/leases/lookup", map[string]interface{}{"lease_id": lease})
		return err == nil
	}
	a, b := issue(), issue()
	if !alive(a) || !alive(b) {
		t.Fatal("leases should exist")
	}

	if err := c.RevokePrefix(ctx, "ssh-leash/creds/claude-agent"); err != nil {
		t.Fatal(err)
	}
	if alive(a) || alive(b) {
		t.Fatal("leases under the prefix should be revoked")
	}
	// Revoking an empty prefix is fine (a second freeze, say).
	if err := c.RevokePrefix(ctx, "ssh-leash/creds/claude-agent"); err != nil {
		t.Fatalf("revoking again: %v", err)
	}
}
