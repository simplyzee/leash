/*
Copyright 2026 simplyzee.
*/

// Command webui serves the Leash web UI in the cluster, behind an
// authenticating proxy in the same pod. See docs/web-ui.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	leashv1 "github.com/simplyzee/leash/api/v1"
	"github.com/simplyzee/leash/internal/audit"
	"github.com/simplyzee/leash/internal/cli"
	"github.com/simplyzee/leash/internal/webui"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		listen       = flag.String("listen", "127.0.0.1:8081", "address to serve on")
		auth         = flag.String("auth", "proxy", "proxy: impersonate the user an auth proxy in the same pod signed in; kubeconfig: act as the kubeconfig's own user (for development)")
		writeActions = flag.Bool("write-actions", false, "allow approving, denying, freezing and unfreezing")
		userHeader   = flag.String("user-header", webui.DefaultUserHeader, "header the auth proxy puts the user name in")
		groupsHeader = flag.String("groups-header", webui.DefaultGroupsHeader, "header the auth proxy puts the user's groups in")
		userPrefix   = flag.String("user-prefix", "", "added to user names, to match the API server's --oidc-username-prefix")
		groupsPrefix = flag.String("groups-prefix", "", "added to group names, to match the API server's --oidc-groups-prefix")
		traceURL     = flag.String("trace-url", "", "link to a run's trace; {traceID} is replaced")
		anyAddress   = flag.Bool("insecure-listen-any-address", false, "with --auth=proxy, allow a non-loopback --listen. Only safe if nothing but the auth proxy can reach the UI")
	)
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(leashv1.AddToScheme(scheme))
	cfg, err := config.GetConfig()
	if err != nil {
		return err
	}
	cfg.UserAgent = "leash-webui/" + cli.Version

	var clients webui.Clients
	switch *auth {
	case "proxy":
		if !*anyAddress && !loopback(*listen) {
			return fmt.Errorf("--listen %s isn't a loopback address: the UI trusts the auth proxy's headers, so only the proxy may reach it. "+
				"Run the proxy in the same pod, or pass --insecure-listen-any-address if a network policy keeps everything else out", *listen)
		}
		clients = &webui.ProxyClients{Config: cfg, Scheme: scheme,
			UserHeader: *userHeader, GroupsHeader: *groupsHeader, UserPrefix: *userPrefix, GroupsPrefix: *groupsPrefix}
	case "kubeconfig":
		c, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			return err
		}
		clients = &webui.LocalClients{Client: c}
	default:
		return fmt.Errorf("--auth must be proxy or kubeconfig, not %q", *auth)
	}

	srv := &webui.Server{
		Clients: clients, WriteActions: *writeActions, TraceURL: *traceURL, Version: cli.Version, Log: log,
		Audit: audit.NewWriter(os.Stdout, "webui"),
	}
	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdown)
	}()
	log.Info("serving the Leash web UI", "listen", *listen, "auth", *auth, "writeActions", *writeActions)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// loopback reports whether addr only listens on a loopback interface.
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
