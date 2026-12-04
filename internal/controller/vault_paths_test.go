/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"strings"
	"testing"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

func TestVaultPathsAllowed(t *testing.T) {
	allowed := []string{"secret/data/agents/{namespace}/", "database/creds/{namespace}-reader"}
	id := func(ns string, paths ...string) *leashv1alpha1.AgentIdentity {
		i := newIdentity(func(i *leashv1alpha1.AgentIdentity) { i.Spec.Vault.SecretPaths = paths })
		i.Namespace = ns
		return i
	}
	for _, ok := range [][]string{
		{"secret/data/agents/team-a/github-token"},
		{"secret/data/agents/team-a/*", "database/creds/team-a-reader"},
	} {
		if err := VaultPathsAllowed(id("team-a", ok...), allowed); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	for _, bad := range [][]string{
		{"secret/data/agents/team-b/github-token"}, // another namespace
		{"secret/data/agents/team-a*"},             // not under the prefix
		{"secret/data/*"},
		{"database/creds/team-a-reader-admin"}, // exact entries are exact
	} {
		err := VaultPathsAllowed(id("team-a", bad...), allowed)
		if err == nil || !strings.Contains(err.Error(), "outside the paths") || !strings.Contains(err.Error(), "secret/data/agents/team-a/") {
			t.Errorf("%v: err = %v", bad, err)
		}
	}
	if err := VaultPathsAllowed(id("team-a", "secret/data/agents/team-a/x"), nil); err == nil || !strings.Contains(err.Error(), "no Vault path allowlist") {
		t.Errorf("no allowlist: %v", err)
	}
}

func TestDotSegmentsRefused(t *testing.T) {
	for _, p := range []string{"secret/data/agents/a/../b", "secret/./data/x"} {
		i := newIdentity(func(i *leashv1alpha1.AgentIdentity) { i.Spec.Vault.SecretPaths = []string{p} })
		if err := ValidateIdentity(i); err == nil || !strings.Contains(err.Error(), ". and ..") {
			t.Errorf("%q: %v", p, err)
		}
	}
}

// An identity granted before the allowlist existed, or that falls outside it
// later, loses what Leash made for it.
func TestIdentityOutsideAllowlistLosesVaultAccess(t *testing.T) {
	v := newFakeVault()
	id := newIdentity(nil)
	r, c := newIdentityReconciler(t, v, id, newPolicy(nil))
	reconcileIdentity(t, r, id)
	got := getIdentity(t, c, id)
	if got.Status.Vault == nil || len(v.policies) != 1 {
		t.Fatalf("setup: %#v %v", got.Status.Vault, v.policies)
	}

	r.VaultAllowedPaths = []string{"secret/data/other/"}
	reconcileIdentity(t, r, id)
	got = getIdentity(t, c, id)
	if len(v.policies) != 0 || len(v.roles) != 0 {
		t.Fatalf("Vault objects left behind: %v %v", v.policies, v.roles)
	}
	if got.Status.Vault != nil || got.Status.Phase != leashv1alpha1.PhaseError {
		t.Fatalf("status = %#v", got.Status)
	}
	assertIdentityReady(t, got, "False")
	for _, cond := range got.Status.Conditions {
		if cond.Type == "Ready" && cond.Reason != ReasonVaultPathsRefused {
			t.Fatalf("reason = %q", cond.Reason)
		}
	}

	// Without an allowlist nothing is granted to a new identity either.
	v2 := newFakeVault()
	id2 := newIdentity(nil)
	r2, _ := newIdentityReconciler(t, v2, id2, newPolicy(nil))
	r2.VaultAllowedPaths = nil
	reconcileIdentity(t, r2, id2)
	if len(v2.policies) != 0 {
		t.Fatalf("granted without an allowlist: %v", v2.policies)
	}
}
