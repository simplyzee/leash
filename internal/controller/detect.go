/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

// What "auto" looks at when the CiliumNetworkPolicy API is served.
const (
	gkeDataplaneV2DaemonSet = "anetd" // GKE Dataplane V2's networking controller, in kube-system
	aksNodeLabel            = "kubernetes.azure.com/cluster"
	ciliumConfigMap         = "cilium-config" // in kube-system
	ciliumL7ProxyKey        = "enable-l7-proxy"
)

// +kubebuilder:rbac:groups=apps,resources=daemonsets,resourceNames=anetd,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,resourceNames=cilium-config,verbs=get
// +kubebuilder:rbac:groups="",resources=nodes,verbs=list

// BackendChoice is the backend DetectBackend chose, and why.
type BackendChoice struct {
	Name   string
	Reason string
}

// DetectBackend resolves the backend mode. "cilium" and "kubernetes" are used
// as given. "auto" picks cilium only when the CiliumNetworkPolicy API is
// served and nothing shows that Cilium can't enforce the policies Leash
// writes (domain-name rules through Cilium's DNS proxy, and deny rules).
// Otherwise it picks kubernetes, which fails closed: rules it can't enforce
// stay blocked and the policy reports Degraded.
//
// r should read straight from the API server, not from a cache.
func DetectBackend(ctx context.Context, dc discovery.DiscoveryInterface, r client.Reader, mode string) (BackendChoice, error) {
	switch mode {
	case string(leashv1.BackendCilium), string(leashv1.BackendKubernetes):
		return BackendChoice{Name: mode, Reason: "set by --network-backend"}, nil
	case backendModeAuto, "":
	default:
		return BackendChoice{}, fmt.Errorf("unknown --network-backend %q: want auto, cilium or kubernetes", mode)
	}
	kube := func(reason string) (BackendChoice, error) {
		return BackendChoice{Name: string(leashv1.BackendKubernetes), Reason: reason}, nil
	}

	served, err := ciliumPolicyAPIServed(dc)
	if err != nil {
		return BackendChoice{}, err
	}
	if !served {
		return kube("the CiliumNetworkPolicy API isn't served")
	}

	// GKE Dataplane V2 runs Cilium as anetd but doesn't support the
	// CiliumNetworkPolicy API.
	if err := r.Get(ctx, client.ObjectKey{Namespace: "kube-system", Name: gkeDataplaneV2DaemonSet}, &appsv1.DaemonSet{}); err == nil {
		return kube("GKE Dataplane V2 doesn't support the CiliumNetworkPolicy API")
	} else if !apierrors.IsNotFound(err) {
		return BackendChoice{}, probeError("GKE Dataplane V2", err)
	}

	// AKS's managed Cilium supports domain-name rules only with Advanced
	// Container Networking Services, which can't be seen from inside the cluster.
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes, client.HasLabels{aksNodeLabel}, client.Limit(1)); err != nil {
		return BackendChoice{}, probeError("AKS", err)
	}
	if len(nodes.Items) > 0 {
		return kube("on AKS, Cilium enforces domain-name rules only with Advanced Container Networking Services; " +
			"if it's enabled, set --network-backend=cilium (controller.networkBackend in the chart)")
	}

	// Domain-name rules go through Cilium's DNS proxy, part of its L7 proxy.
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: "kube-system", Name: ciliumConfigMap}, cm); err == nil {
		if cm.Data[ciliumL7ProxyKey] == "false" {
			return kube("Cilium's L7 proxy is off (" + ciliumL7ProxyKey + ": false), so it can't enforce domain-name rules")
		}
	} else if !apierrors.IsNotFound(err) {
		return BackendChoice{}, probeError("Cilium's configuration", err)
	}

	return BackendChoice{Name: string(leashv1.BackendCilium), Reason: "the CiliumNetworkPolicy API is served"}, nil
}

func ciliumPolicyAPIServed(dc discovery.DiscoveryInterface) (bool, error) {
	resources, err := dc.ServerResourcesForGroupVersion(CiliumNetworkPolicyGVK.GroupVersion().String())
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("discovering %s: %w", CiliumNetworkPolicyGVK.GroupVersion(), err)
	}
	for _, r := range resources.APIResources {
		if r.Kind == CiliumNetworkPolicyGVK.Kind {
			return true, nil
		}
	}
	return false, nil
}

func probeError(what string, err error) error {
	return fmt.Errorf("--network-backend=auto couldn't check for %s (%w); set --network-backend to cilium or kubernetes", what, err)
}
