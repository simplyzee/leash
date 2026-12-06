/*
Copyright 2026 simplyzee.
*/

package main

import (
	"flag"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	leashv1 "github.com/simplyzee/leash/api/v1"
	"github.com/simplyzee/leash/internal/audit"
	"github.com/simplyzee/leash/internal/controller"
	"github.com/simplyzee/leash/internal/vault"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(leashv1.AddToScheme(scheme))
}

func main() {
	var (
		metricsAddr          string
		probeAddr            string
		enableLeaderElection bool
		networkBackend       string
		clusterDomain        string
		vaultAddr            string
		vaultAuthMount       string
		vaultRole            string
		vaultTokenPath       string
		vaultAllowedPaths    string
		vaultSweepInterval   time.Duration
		migrateStorage       bool
		gatewayNamespace     string
		gatewayLabel         string
		gatewayPort          int
		runRetention         time.Duration
		auditLog             bool
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Address the metrics endpoint binds to. Use 0 to disable.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the health probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false, "Enable leader election so only one manager is active.")
	flag.StringVar(&networkBackend, "network-backend", "auto",
		"Network policy backend: auto (cilium if the CiliumNetworkPolicy API exists, otherwise kubernetes), cilium, or kubernetes.")
	flag.StringVar(&clusterDomain, "cluster-domain", "cluster.local", "Cluster DNS domain, used to allow lookups of in-cluster services.")
	flag.StringVar(&vaultAddr, "vault-addr", "",
		"Vault address. Enables AgentIdentity Vault integration. Also read from VAULT_ADDR; TLS and namespace settings come from the standard VAULT_* variables.")
	flag.StringVar(&vaultAuthMount, "vault-auth-mount", "kubernetes", "Kubernetes auth mount Leash itself logs in with.")
	flag.StringVar(&vaultRole, "vault-role", "leash", "Vault role Leash itself logs in as. Ignored when VAULT_TOKEN is set.")
	flag.StringVar(&vaultTokenPath, "vault-token-path", vault.DefaultTokenPath, "ServiceAccount token Leash logs in to Vault with.")
	flag.StringVar(&vaultAllowedPaths, "vault-allowed-paths", "",
		"Comma-separated Vault paths AgentIdentities may grant: prefixes ending in / or exact paths, with {namespace} for the identity's namespace. Empty: AgentIdentities get no Vault access.")
	flag.DurationVar(&vaultSweepInterval, "vault-token-sweep-interval", 30*time.Second,
		"How often Leash revokes the Vault tokens of exited agent pods (AgentIdentities with vault.authMethod jwt). 0 disables.")
	flag.BoolVar(&migrateStorage, "migrate-storage", true,
		"Rewrite Leash objects still stored as v1alpha1 so they're stored as v1, then drop v1alpha1 from the CRDs' storedVersions.")
	flag.StringVar(&gatewayNamespace, "gateway-namespace", "leash-system",
		"Namespace of the Leash gateway. Policies with spec.models or spec.mcp are allowed egress to it. Empty disables.")
	flag.StringVar(&gatewayLabel, "gateway-label", "app.kubernetes.io/name=leash-gateway", "Label (key=value) selecting the gateway pods.")
	flag.IntVar(&gatewayPort, "gateway-port", 8080, "Gateway port.")
	flag.DurationVar(&runRetention, "agentrun-retention", controller.DefaultRunRetention, "How long a Completed AgentRun is kept.")
	flag.BoolVar(&auditLog, "audit-log", true, "Write kill-switch changes as JSON audit lines to stdout.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	ctx := ctrl.SetupSignalHandler()
	cfg := ctrl.GetConfigOrDie()

	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		setupLog.Error(err, "unable to create discovery client")
		os.Exit(1)
	}
	// Read straight from the API server: the manager's cache isn't running yet.
	directClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		setupLog.Error(err, "unable to create client")
		os.Exit(1)
	}
	choice, err := controller.DetectBackend(ctx, dc, directClient, networkBackend)
	if err != nil {
		setupLog.Error(err, "unable to select network backend")
		os.Exit(1)
	}
	backendName := choice.Name
	var gateway *controller.GatewayTarget
	if gatewayNamespace != "" {
		k, v, ok := strings.Cut(gatewayLabel, "=")
		if !ok || k == "" {
			setupLog.Error(nil, "--gateway-label must be key=value", "value", gatewayLabel)
			os.Exit(1)
		}
		gateway = &controller.GatewayTarget{Namespace: gatewayNamespace, Labels: map[string]string{k: v}, Port: int32(gatewayPort)}
	}
	backend, err := controller.NewBackend(backendName, clusterDomain, gateway)
	if err != nil {
		setupLog.Error(err, "unable to create network backend")
		os.Exit(1)
	}
	setupLog.Info("network backend selected", "backend", backend.Name(), "mode", networkBackend, "reason", choice.Reason)
	if backend.Name() == string(leashv1.BackendKubernetes) {
		setupLog.Info("Cilium not in use: FQDN rules will be blocked and reported as Degraded; use egress.cidrs for external destinations")
	}

	var auditSink audit.Sink = audit.Discard{}
	if auditLog {
		auditSink = audit.NewWriter(os.Stdout, "operator")
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "leash.simplyzee.dev",
	})
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}

	if err := (&controller.AgentPolicyReconciler{
		Client:    mgr.GetClient(),
		Scheme:    mgr.GetScheme(),
		Recorder:  mgr.GetEventRecorderFor("leash"),
		Backend:   backend,
		Audit:     auditSink,
		APIReader: mgr.GetAPIReader(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AgentPolicy")
		os.Exit(1)
	}

	if err := (&controller.AgentRunReconciler{
		Client:    mgr.GetClient(),
		PodReader: mgr.GetAPIReader(),
		Retention: runRetention,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AgentRun")
		os.Exit(1)
	}

	var vaultClient controller.VaultClient
	var vaultTokens controller.TokenVault
	if vaultAddr != "" || os.Getenv("VAULT_ADDR") != "" {
		vc, err := vault.New(vault.Config{Address: vaultAddr, AuthMount: vaultAuthMount, Role: vaultRole, TokenPath: vaultTokenPath})
		if err != nil {
			setupLog.Error(err, "unable to create Vault client")
			os.Exit(1)
		}
		vaultClient = vc
		vaultTokens = vc
		setupLog.Info("Vault integration enabled", "address", vc.API().Address())
	} else {
		setupLog.Info("Vault integration disabled: AgentIdentities with spec.vault will report VaultNotConfigured")
	}

	if err := (&controller.AgentIdentityReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		Recorder:          mgr.GetEventRecorderFor("leash"),
		Vault:             vaultClient,
		VaultAllowedPaths: splitList(vaultAllowedPaths),
		Audit:             auditSink,
		APIReader:         mgr.GetAPIReader(),
	}).SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AgentIdentity")
		os.Exit(1)
	}

	if migrateStorage {
		if err := mgr.Add(&controller.StorageMigrator{
			Client: mgr.GetClient(),
			Reader: mgr.GetAPIReader(),
			Log:    ctrl.Log.WithName("storage-migration"),
		}); err != nil {
			setupLog.Error(err, "unable to add the storage migration")
			os.Exit(1)
		}
	}

	if vaultTokens != nil && vaultSweepInterval > 0 {
		pods, err := mgr.GetCache().GetInformer(ctx, &corev1.Pod{})
		if err != nil {
			setupLog.Error(err, "unable to watch pods for the Vault token sweeper")
			os.Exit(1)
		}
		if err := mgr.Add(&controller.TokenSweeper{
			Pods:     pods,
			Client:   mgr.GetClient(),
			Vault:    vaultTokens,
			Recorder: mgr.GetEventRecorderFor("leash"),
			Audit:    auditSink,
			Log:      ctrl.Log.WithName("token-sweeper"),
			Interval: vaultSweepInterval,
			Grace:    controller.DefaultTokenGrace,
		}); err != nil {
			setupLog.Error(err, "unable to add the Vault token sweeper")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
