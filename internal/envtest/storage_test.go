//go:build envtest

/*
Copyright 2026 simplyzee.
*/

package envtest

import (
	"context"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
	"github.com/simplyzee/leash/internal/controller"
)

var leashCRDs = []string{
	"agentpolicies.leash.simplyzee.dev", "agentidentities.leash.simplyzee.dev",
	"agentruns.leash.simplyzee.dev", "toolapprovals.leash.simplyzee.dev",
}

func getCRD(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	if err := k8s.Get(context.Background(), types.NamespacedName{Name: name}, crd); err != nil {
		t.Fatal(err)
	}
	return crd
}

// v1alpha1 still works: it's served, and an object written through it reads
// back as v1.
func TestV1alpha1StillServed(t *testing.T) {
	ctx := context.Background()
	old := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "leash.simplyzee.dev/v1alpha1",
		"kind":       "AgentPolicy",
		"metadata":   map[string]interface{}{"name": "from-v1alpha1", "namespace": ns},
		"spec": map[string]interface{}{
			"agentSelector": map[string]interface{}{"matchLabels": map[string]interface{}{"app": "old"}},
			"egress":        map[string]interface{}{"fqdns": []interface{}{map[string]interface{}{"matchName": "api.anthropic.com"}}},
			"models":        map[string]interface{}{"allow": []interface{}{"claude-sonnet-*"}},
		},
	}}
	if err := k8s.Create(ctx, old); err != nil {
		t.Fatalf("creating through v1alpha1: %v", err)
	}
	got := &leashv1.AgentPolicy{}
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: "from-v1alpha1"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Models.Allow[0] != "claude-sonnet-*" || got.Spec.Egress.FQDNs[0].Ports[0] != 443 {
		t.Fatalf("read as v1: %+v", got.Spec)
	}
	for _, name := range leashCRDs {
		crd := getCRD(t, name)
		versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
		var served []string
		for _, v := range versions {
			vm := v.(map[string]interface{})
			if vm["served"] == true {
				served = append(served, vm["name"].(string))
			}
			if vm["name"] == "v1alpha1" && vm["deprecated"] != true {
				t.Errorf("%s: v1alpha1 isn't marked deprecated", name)
			}
			if vm["name"] == "v1" && vm["storage"] != true {
				t.Errorf("%s: v1 isn't the storage version", name)
			}
		}
		if !slices.Contains(served, "v1") || !slices.Contains(served, "v1alpha1") {
			t.Errorf("%s serves %v", name, served)
		}
	}
}

func TestStorageMigration(t *testing.T) {
	ctx := context.Background()
	p := validPolicy("migrate-me")
	expectCreate(t, p, "")
	before := &leashv1.AgentPolicy{}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(p), before); err != nil {
		t.Fatal(err)
	}

	// As on a cluster upgraded from v0.x: objects may still be stored as v1alpha1.
	for _, name := range leashCRDs {
		crd := getCRD(t, name)
		patch := []byte(`{"status":{"storedVersions":["v1alpha1","v1"]}}`)
		if err := k8s.Status().Patch(ctx, crd, client.RawPatch(types.MergePatchType, patch)); err != nil {
			t.Fatalf("setting storedVersions on %s: %v", name, err)
		}
	}

	m := &controller.StorageMigrator{Client: k8s, Reader: k8s, Log: logr.Discard()}
	if err := m.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range leashCRDs {
		stored, _, _ := unstructured.NestedStringSlice(getCRD(t, name).Object, "status", "storedVersions")
		if len(stored) != 1 || stored[0] != "v1" {
			t.Errorf("%s storedVersions = %v, want [v1]", name, stored)
		}
	}
	// Here every object is already stored as v1, so the rewrite changes no
	// bytes and the API server keeps the resourceVersion. On an upgraded
	// cluster the stored bytes say v1alpha1, so the same update writes them
	// again as v1. Either way the object itself must be unchanged.
	after := &leashv1.AgentPolicy{}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(p), after); err != nil {
		t.Fatal(err)
	}
	if after.Generation != before.Generation || !equality.Semantic.DeepEqual(after.Spec, before.Spec) {
		t.Fatalf("rewriting changed the object: generation %d -> %d", before.Generation, after.Generation)
	}

	// A second run finds nothing to do.
	if err := m.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
}
