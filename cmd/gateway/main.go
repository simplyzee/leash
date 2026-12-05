/*
Copyright 2026 simplyzee.
*/

// Command gateway runs the Leash gateway: a proxy for model APIs and MCP servers
// that enforces AgentPolicy model allowlists, token budgets and MCP tool rules.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
	"github.com/simplyzee/leash/internal/gateway"
	"github.com/simplyzee/leash/internal/ratelimit"
	"github.com/simplyzee/leash/internal/tracing"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(leashv1alpha1.AddToScheme(scheme))
}

func main() {
	var (
		listenAddr    string
		metricsAddr   string
		probeAddr     string
		configPath    string
		flushInterval time.Duration
		approvalPoll  time.Duration
		auditLog      bool
		slackAddr     string
		slackUsers    string
		peerAddr      string
		peerTokenFile string
	)
	flag.StringVar(&listenAddr, "listen-address", ":8080", "Address agents connect to.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":9090", "Prometheus metrics address. Use 0 to disable.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Health probe address.")
	flag.StringVar(&configPath, "config", "/etc/leash/gateway.yaml", "Provider and MCP server registry.")
	flag.DurationVar(&flushInterval, "usage-flush-interval", 15*time.Second, "How often token usage is written to AgentPolicy status.")
	flag.BoolVar(&auditLog, "audit-log", true, "Write every decision as a JSON audit line to stdout.")
	flag.StringVar(&slackAddr, "slack-listen-address", ":8082",
		"Address for Slack's button clicks (needs SLACK_SIGNING_SECRET). Kept apart from the agents' port so only it is exposed to Slack.")
	flag.StringVar(&slackUsers, "slack-approvers", "", "Comma-separated Slack user IDs allowed to approve or deny. Empty: anyone in the channel.")
	flag.DurationVar(&approvalPoll, "approval-poll-interval", 2*time.Second, "How often a waiting tool call checks its ToolApproval.")
	flag.StringVar(&peerAddr, "peer-listen-address", ":8083",
		"Address other gateway replicas send rate limit counts to. Empty: don't share counts; each replica allows an equal share of each limit.")
	flag.StringVar(&peerTokenFile, "peer-token-file", "/var/run/secrets/leash/peer/token",
		"Projected service account token, with audience "+gateway.PeerAudience+", that this replica presents to the others.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("gateway")

	cfg, err := gateway.LoadConfig(configPath)
	if err != nil {
		setupLog.Error(err, "loading config", "path", configPath)
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()

	tracingOn, stopTracing, err := tracing.Setup(ctx, "leash-gateway")
	if err != nil {
		setupLog.Error(err, "setting up tracing")
		os.Exit(1)
	}
	if tracingOn {
		setupLog.Info("tracing enabled")
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := stopTracing(shutdownCtx); err != nil {
				setupLog.Error(err, "flushing traces")
			}
		}()
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		// The gateway caches every pod; keep the cache small.
		Cache: cache.Options{DefaultTransform: cache.TransformStripManagedFields()},
		// One replica keeps token counts in one place; see docs/gateway.md.
		LeaderElection: false,
	})
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &corev1.Pod{}, gateway.PodIPIndex, gateway.IndexPodIPs); err != nil {
		setupLog.Error(err, "indexing pods by IP")
		os.Exit(1)
	}

	statusStore := &gateway.StatusStore{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}
	budget := gateway.NewBudget(statusStore)
	approver := &gateway.KubeApprover{
		Client:       mgr.GetClient(),
		PollInterval: approvalPoll,
		OnNotifyErr:  func(err error) { log.Error(err, "sending approval notification") },
	}
	signingSecret := os.Getenv("SLACK_SIGNING_SECRET")
	if hook := os.Getenv("SLACK_WEBHOOK_URL"); hook != "" {
		approver.Notifier = &gateway.SlackNotifier{WebhookURL: hook, Interactive: signingSecret != ""}
		setupLog.Info("Slack approval notifications enabled", "buttons", signingSecret != "")
	}
	if signingSecret != "" {
		approvers := map[string]bool{}
		for _, u := range strings.Split(slackUsers, ",") {
			if u = strings.TrimSpace(u); u != "" {
				approvers[u] = true
			}
		}
		slack := &gateway.SlackInteractions{
			SigningSecret: signingSecret,
			// Reads uncached: a click must see the current decision.
			Client:    uncachedReads{Client: mgr.GetClient(), reader: mgr.GetAPIReader()},
			Approvers: approvers,
			Log:       log.WithName("slack"),
		}
		mux := http.NewServeMux()
		mux.Handle("/slack/interactions", slack)
		if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			hs := &http.Server{Addr: slackAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
			go func() {
				<-ctx.Done()
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = hs.Shutdown(shutdownCtx)
			}()
			log.Info("serving Slack interactions", "address", slackAddr, "approvers", len(approvers))
			if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})); err != nil {
			setupLog.Error(err, "adding Slack server")
			os.Exit(1)
		}
	}

	// AgentRuns are written, never watched: read them uncached so the gateway
	// does not cache every AgentRun in the cluster.
	runs := gateway.NewRunRecorder(&gateway.KubeRunStore{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()})
	sinks := audit.Multi{runs}
	if auditLog {
		sinks = append(sinks, audit.NewWriter(os.Stdout, "gateway"))
	}

	srv := &gateway.Server{
		Config:   cfg,
		Resolver: &gateway.KubeResolver{Client: mgr.GetClient()},
		Budget:   budget,
		Approver: approver,
		Metrics:  gateway.NewMetrics(metrics.Registry),
		Audit:    sinks,
		Log:      log,
	}

	limiter := ratelimit.New(nil)
	srv.Limiter = limiter
	srv.RateLimited = gateway.NewRateLimitRecorder(statusStore)
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		srv.RateLimited.Run(ctx, flushInterval, func(err error) { log.Error(err, "saving rate limit status") })
		return nil
	})); err != nil {
		setupLog.Error(err, "adding rate limit status flusher")
		os.Exit(1)
	}
	if peerAddr != "" {
		if err := addPeers(ctx, mgr, limiter, peerAddr, peerTokenFile, log.WithName("peers")); err != nil {
			// Not fatal: each replica then allows an equal share of each limit.
			setupLog.Error(err, "not sharing rate limit counts between replicas")
		}
	}

	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		budget.Run(ctx, flushInterval, func(err error) { log.Error(err, "saving token usage") })
		return nil
	})); err != nil {
		setupLog.Error(err, "adding usage flusher")
		os.Exit(1)
	}
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		runs.Run(ctx, flushInterval, func(err error) { log.Error(err, "saving AgentRuns") })
		return nil
	})); err != nil {
		setupLog.Error(err, "adding AgentRun flusher")
		os.Exit(1)
	}

	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		if !mgr.GetCache().WaitForCacheSync(ctx) {
			return errors.New("cache did not sync")
		}
		hs := &http.Server{
			Addr:              listenAddr,
			Handler:           srv,
			ReadHeaderTimeout: 10 * time.Second,
			// No write timeout: responses stream, and approvals can hold a call open.
		}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = hs.Shutdown(shutdownCtx)
		}()
		log.Info("serving", "address", listenAddr,
			"providers", len(cfg.Providers), "mcpServers", len(cfg.MCPServers))
		if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})); err != nil {
		setupLog.Error(err, "adding HTTP server")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "gateway stopped")
		os.Exit(1)
	}
}

// uncachedReads reads from the API server and writes through the manager's client.
type uncachedReads struct {
	client.Client
	reader client.Reader
}

func (c uncachedReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}

// addPeers shares rate limit counts with the gateway's other replicas: the pods
// in its namespace with its own app.kubernetes.io/name and instance labels.
func addPeers(ctx context.Context, mgr manager.Manager, limiter *ratelimit.Limiter, addr, tokenFile string, log logr.Logger) error {
	name, ns := os.Getenv("POD_NAME"), os.Getenv("POD_NAMESPACE")
	if name == "" || ns == "" {
		return errors.New("POD_NAME and POD_NAMESPACE must be set (downward API)")
	}
	if _, err := os.Stat(tokenFile); err != nil {
		return fmt.Errorf("peer token: %w", err)
	}
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--peer-listen-address: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return fmt.Errorf("--peer-listen-address: %w", err)
	}
	self := &corev1.Pod{}
	if err := mgr.GetAPIReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, self); err != nil {
		return fmt.Errorf("reading this pod: %w", err)
	}
	match := labels.Set{}
	for _, l := range []string{"app.kubernetes.io/name", "app.kubernetes.io/instance"} {
		if v, ok := self.Labels[l]; ok {
			match[l] = v
		}
	}
	if len(match) == 0 {
		return errors.New("this pod has no app.kubernetes.io/name label to find the other replicas by")
	}
	sa := self.Spec.ServiceAccountName
	if sa == "" {
		sa = "default"
	}
	peers := &gateway.Peers{
		Limiter:   limiter,
		Reader:    mgr.GetClient(),
		Namespace: ns,
		Selector:  labels.SelectorFromSet(match),
		SelfIP:    self.Status.PodIP,
		Port:      port,
		TokenFile: tokenFile,
		Reviewer:  mgr.GetClient(),
		Username:  "system:serviceaccount:" + ns + ":" + sa,
		Log:       log,
	}
	return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		if !mgr.GetCache().WaitForCacheSync(ctx) {
			return errors.New("cache did not sync")
		}
		hs := &http.Server{Addr: addr, Handler: peers, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = hs.Shutdown(shutdownCtx)
		}()
		go peers.Run(ctx, time.Second)
		log.Info("sharing rate limit counts", "address", addr, "selector", match.String())
		if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}))
}
