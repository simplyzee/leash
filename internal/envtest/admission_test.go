//go:build envtest

/*
Copyright 2026 simplyzee.
*/

package envtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
	"github.com/simplyzee/leash/internal/gateway"
)

// as returns a client acting as user, with full rights, so only the
// admission policy can refuse it.
func as(t *testing.T, user string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(restCfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters", "system:authenticated"}}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func applyAdmissionPolicy(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "admission", "toolapproval-decisions.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := dec.Decode(&obj.Object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if len(obj.Object) == 0 {
			continue
		}
		if err := k8s.Create(context.Background(), obj); err != nil {
			t.Fatalf("creating %s: %v", obj.GetKind(), err)
		}
	}
}

func pendingApproval(t *testing.T, name string) *leashv1.ToolApproval {
	t.Helper()
	ta := &leashv1.ToolApproval{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: leashv1.ToolApprovalSpec{Policy: "agent", Pod: "agent-0", ServiceAccount: "agent-sa",
			Server: "github", Tool: "merge_pull_request"},
	}
	if err := k8s.Create(context.Background(), ta); err != nil {
		t.Fatal(err)
	}
	return ta
}

// decide patches a decision as c, with decidedBy who ("" leaves it out).
func decide(c client.Client, ta *leashv1.ToolApproval, who string) error {
	cur := ta.DeepCopy()
	cur.Spec.Decision = leashv1.DecisionApproved
	cur.Spec.DecidedBy = who
	if who != "" {
		now := metav1.Now()
		cur.Spec.DecidedAt = &now
	}
	return c.Patch(context.Background(), cur, client.MergeFrom(ta))
}

func TestToolApprovalDecisionsPolicy(t *testing.T) {
	applyAdmissionPolicy(t)
	t.Cleanup(func() { removeAdmissionPolicy(t) })
	alice := as(t, "alice@example.com")

	// Policies take effect shortly after they're created: wait until a
	// decision without decidedBy is refused.
	if !eventuallyEnforced(t, true) {
		t.Fatal("the admission policy never took effect")
	}

	cases := []struct {
		name    string
		client  client.Client
		who     string
		wantErr string
	}{
		{"no decidedBy", alice, "", "a decision needs spec.decidedBy set to your user name, alice@example.com"},
		{"someone else's name", alice, "bob@example.com", "spec.decidedBy must be your user name, alice@example.com"},
		{"a Slack decision by a person", alice, gateway.SlackDecider("U123"), "must be your user name"},
		{"the agent itself", as(t, "system:serviceaccount:"+ns+":agent-sa"), "system:serviceaccount:" + ns + ":agent-sa", "an agent can't decide its own tool call"},
		{"own name", alice, "alice@example.com", ""},
		{"the gateway, for Slack", as(t, "system:serviceaccount:leash-system:leash-gateway"), gateway.SlackDecider("U123"), ""},
		{"the gateway, as itself", as(t, "system:serviceaccount:leash-system:leash-gateway"), "system:serviceaccount:leash-system:leash-gateway", "must be your user name"},
		{"the operator", as(t, "system:serviceaccount:leash-system:leash-controller-manager"), "system:serviceaccount:leash-system:leash-controller-manager", "the Leash operator can't decide"},
		{"the web UI, as itself", as(t, "system:serviceaccount:leash-system:leash-webui"), "system:serviceaccount:leash-system:leash-webui", "the Leash web UI can't decide"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ta := pendingApproval(t, "decide-"+string(rune('a'+i)))
			err := decide(tc.client, ta, tc.who)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("want allowed, got %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("want %q, got %v", tc.wantErr, err)
			}
		})
	}

	// The gateway creates ToolApprovals without a decision: allowed.
	gw := as(t, "system:serviceaccount:leash-system:leash-gateway")
	created := &leashv1.ToolApproval{ObjectMeta: metav1.ObjectMeta{Name: "from-gateway", Namespace: ns},
		Spec: leashv1.ToolApprovalSpec{Policy: "agent", Pod: "agent-0", Server: "github", Tool: "x"}}
	if err := gw.Create(context.Background(), created); err != nil {
		t.Fatalf("the gateway creating a ToolApproval: %v", err)
	}
	// A reason added after the decision isn't a new decision.
	decided := pendingApproval(t, "decided")
	if err := decide(alice, decided, "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	cur := &leashv1.ToolApproval{}
	_ = k8s.Get(context.Background(), client.ObjectKeyFromObject(decided), cur)
	cur.Spec.Reason = "checked the diff"
	if err := as(t, "carol@example.com").Update(context.Background(), cur); err != nil {
		t.Fatalf("adding a reason later: %v", err)
	}
	// And decidedBy is final once decided.
	_ = k8s.Get(context.Background(), client.ObjectKeyFromObject(decided), cur)
	cur.Spec.DecidedBy = "carol@example.com"
	if err := as(t, "carol@example.com").Update(context.Background(), cur); err == nil || !strings.Contains(err.Error(), "final") {
		t.Fatalf("rewriting decidedBy: %v", err)
	}
}

var probes int

// eventuallyEnforced waits until a decision without decidedBy is refused
// (enforced) or allowed (!enforced), probing with a fresh ToolApproval each
// time.
func eventuallyEnforced(t *testing.T, enforced bool) bool {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		probes++
		err := decide(k8s, pendingApproval(t, fmt.Sprintf("probe-%d", probes)), "")
		if refused := err != nil && strings.Contains(err.Error(), "spec.decidedBy"); refused == enforced {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

// removeAdmissionPolicy deletes the policy and waits until it no longer
// applies, so other tests' approvals aren't checked by it.
func removeAdmissionPolicy(t *testing.T) {
	for _, kind := range []string{"ValidatingAdmissionPolicyBinding", "ValidatingAdmissionPolicy"} {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("admissionregistration.k8s.io/v1")
		u.SetKind(kind)
		u.SetName("leash-toolapproval-decisions")
		_ = k8s.Delete(context.Background(), u)
	}
	if !eventuallyEnforced(t, false) {
		t.Error("the admission policy still applies after being deleted")
	}
}
