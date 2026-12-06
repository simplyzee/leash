/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

// Storage migration: with v1 as the storage version, objects written before it
// are still stored as v1alpha1. Rewriting each one, unchanged, stores it as v1,
// after which v1alpha1 can be dropped from the CRD's status.storedVersions, and
// later from the CRD itself (design 0001).

// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get,resourceNames=agentpolicies.leash.simplyzee.dev;agentidentities.leash.simplyzee.dev;agentruns.leash.simplyzee.dev;toolapprovals.leash.simplyzee.dev
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions/status,verbs=patch,resourceNames=agentpolicies.leash.simplyzee.dev;agentidentities.leash.simplyzee.dev;agentruns.leash.simplyzee.dev;toolapprovals.leash.simplyzee.dev
// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=agentruns,verbs=update
// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=toolapprovals,verbs=get;list;update

// StorageVersion is the version every Leash object is stored as.
const StorageVersion = "v1"

var crdGVK = schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}

// migratedTypes are the Leash CRDs and a list type to read their objects.
var migratedTypes = []struct {
	crd  string
	list func() client.ObjectList
}{
	{"agentpolicies.leash.simplyzee.dev", func() client.ObjectList { return &leashv1.AgentPolicyList{} }},
	{"agentidentities.leash.simplyzee.dev", func() client.ObjectList { return &leashv1.AgentIdentityList{} }},
	{"agentruns.leash.simplyzee.dev", func() client.ObjectList { return &leashv1.AgentRunList{} }},
	{"toolapprovals.leash.simplyzee.dev", func() client.ObjectList { return &leashv1.ToolApprovalList{} }},
}

// StorageMigrator rewrites Leash objects still stored at an older version,
// once, on the leader. It retries every RetryInterval until it succeeds.
type StorageMigrator struct {
	// Client writes the objects and the CRD status.
	Client client.Client
	// Reader reads straight from the API server, so the migrator doesn't
	// start informers for types the operator doesn't otherwise watch.
	Reader        client.Reader
	Log           logr.Logger
	RetryInterval time.Duration
}

// NeedLeaderElection makes the migration run on the leader only.
func (m *StorageMigrator) NeedLeaderElection() bool { return true }

// Start migrates, retrying until it succeeds or ctx ends.
func (m *StorageMigrator) Start(ctx context.Context) error {
	interval := m.RetryInterval
	if interval <= 0 {
		interval = time.Minute
	}
	for {
		err := m.Migrate(ctx)
		if err == nil {
			return nil
		}
		m.Log.Error(err, "storage migration failed; retrying", "in", interval)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// Migrate rewrites the objects of each Leash CRD whose storedVersions lists a
// version other than StorageVersion, then records that only StorageVersion
// is stored.
func (m *StorageMigrator) Migrate(ctx context.Context) error {
	for _, t := range migratedTypes {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(crdGVK)
		if err := m.Reader.Get(ctx, types.NamespacedName{Name: t.crd}, crd); err != nil {
			return fmt.Errorf("reading CRD %s: %w", t.crd, err)
		}
		stored, _, _ := unstructured.NestedStringSlice(crd.Object, "status", "storedVersions")
		if len(stored) == 1 && stored[0] == StorageVersion {
			continue
		}
		if !storesAt(crd, StorageVersion) {
			// The CRDs on the cluster are older than this operator: Helm
			// doesn't upgrade CRDs. Nothing to do until they're applied.
			m.Log.Info("CRD doesn't store "+StorageVersion+" yet; apply the CRDs from this release to migrate", "crd", t.crd)
			continue
		}
		n, err := m.rewriteAll(ctx, t.list())
		if err != nil {
			return fmt.Errorf("rewriting %s: %w", t.crd, err)
		}
		patch := []byte(`{"status":{"storedVersions":["` + StorageVersion + `"]}}`)
		if err := m.Client.Status().Patch(ctx, crd, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return fmt.Errorf("updating storedVersions of %s: %w", t.crd, err)
		}
		m.Log.Info("storage migrated", "crd", t.crd, "objects", n, "from", stored)
	}
	return nil
}

// storesAt reports whether the CRD's storage version is version.
func storesAt(crd *unstructured.Unstructured, version string) bool {
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	for _, v := range versions {
		vm, ok := v.(map[string]interface{})
		if !ok {
			continue
		}
		if vm["name"] == version && vm["storage"] == true {
			return true
		}
	}
	return false
}

// rewriteAll updates every object of the list's type, unchanged, so the API
// server stores it again at the storage version.
func (m *StorageMigrator) rewriteAll(ctx context.Context, list client.ObjectList) (int, error) {
	if err := m.Reader.List(ctx, list); err != nil {
		return 0, err
	}
	objs, err := meta.ExtractList(list)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, o := range objs {
		obj, ok := o.(client.Object)
		if !ok {
			continue
		}
		key := client.ObjectKeyFromObject(obj)
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := m.Reader.Get(ctx, key, obj); err != nil {
				return err
			}
			return m.Client.Update(ctx, obj)
		})
		if apierrors.IsNotFound(err) {
			continue // deleted meanwhile: nothing left to migrate
		}
		if err != nil {
			return n, fmt.Errorf("%s: %w", key, err)
		}
		n++
	}
	return n, nil
}
