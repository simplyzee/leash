/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	discoveryfake "k8s.io/client-go/discovery/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

func fakeDiscovery(cilium bool) *discoveryfake.FakeDiscovery {
	f := &clienttesting.Fake{}
	if cilium {
		f.Resources = []*metav1.APIResourceList{{
			GroupVersion: CiliumNetworkPolicyGVK.GroupVersion().String(),
			APIResources: []metav1.APIResource{{Name: "ciliumnetworkpolicies", Kind: "CiliumNetworkPolicy", Namespaced: true}},
		}}
	}
	return &discoveryfake.FakeDiscovery{Fake: f}
}

func TestDetectBackend(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	anetd := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "anetd", Namespace: "kube-system"}}
	aksNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "aks-1", Labels: map[string]string{aksNodeLabel: "MC_rg_c_uksouth"}}}
	plainNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	ciliumConfig := func(l7 string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: ciliumConfigMap, Namespace: "kube-system"},
			Data:       map[string]string{ciliumL7ProxyKey: l7},
		}
	}

	tests := []struct {
		name       string
		mode       string
		cilium     bool
		objs       []client.Object
		want       string
		wantReason string
	}{
		{name: "explicit cilium is kept", mode: "cilium", objs: []client.Object{anetd}, want: string(leashv1.BackendCilium)},
		{name: "explicit kubernetes is kept", mode: "kubernetes", cilium: true, want: string(leashv1.BackendKubernetes)},
		{name: "no Cilium API", mode: "auto", want: string(leashv1.BackendKubernetes), wantReason: "isn't served"},
		{name: "self-managed Cilium", mode: "auto", cilium: true, objs: []client.Object{plainNode, ciliumConfig("true")}, want: string(leashv1.BackendCilium)},
		{name: "Cilium without its config map", mode: "", cilium: true, objs: []client.Object{plainNode}, want: string(leashv1.BackendCilium)},
		{name: "GKE Dataplane V2", mode: "auto", cilium: true, objs: []client.Object{anetd, plainNode}, want: string(leashv1.BackendKubernetes), wantReason: "GKE Dataplane V2"},
		{name: "AKS managed Cilium", mode: "auto", cilium: true, objs: []client.Object{aksNode, ciliumConfig("true")}, want: string(leashv1.BackendKubernetes), wantReason: "--network-backend=cilium"},
		{name: "Cilium with the L7 proxy off", mode: "auto", cilium: true, objs: []client.Object{plainNode, ciliumConfig("false")}, want: string(leashv1.BackendKubernetes), wantReason: "L7 proxy is off"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objs...).Build()
			got, err := DetectBackend(context.Background(), fakeDiscovery(tt.cilium), c, tt.mode)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != tt.want {
				t.Errorf("backend = %q (%s), want %q", got.Name, got.Reason, tt.want)
			}
			if !strings.Contains(got.Reason, tt.wantReason) {
				t.Errorf("reason = %q, want it to mention %q", got.Reason, tt.wantReason)
			}
		})
	}
}

func TestDetectBackendUnknownMode(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	if _, err := DetectBackend(context.Background(), fakeDiscovery(false), c, "calico"); err == nil {
		t.Fatal("want an error for an unknown mode")
	}
}
