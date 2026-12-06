/*
Copyright 2026 simplyzee.
*/

// Command kubectl-leash is the Leash kubectl plugin. Put it on your PATH and
// run `kubectl leash`.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
	"github.com/simplyzee/leash/internal/cli"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

type globals struct {
	namespace, context, kubeconfig string
	all, help                      bool
}

// splitGlobals takes the kubectl-style flags out of args, wherever they are.
func splitGlobals(args []string) (globals, []string, error) {
	var g globals
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, value, hasValue := strings.Cut(a, "=")
		takeValue := func() (string, error) {
			if hasValue {
				return value, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("flag %s needs a value", name)
			}
			i++
			return args[i], nil
		}
		var err error
		switch name {
		case "-n", "--namespace":
			g.namespace, err = takeValue()
		case "--context":
			g.context, err = takeValue()
		case "--kubeconfig":
			g.kubeconfig, err = takeValue()
		case "-A", "--all-namespaces":
			g.all = !hasValue || value == "true"
		case "-h", "--help", "help":
			g.help = true
		default:
			if strings.HasPrefix(a, "-n") && len(a) > 2 && !strings.HasPrefix(a, "--") {
				g.namespace = a[2:] // -nfoo
				continue
			}
			rest = append(rest, a)
		}
		if err != nil {
			return g, nil, err
		}
	}
	return g, rest, nil
}

func run(args []string) int {
	g, rest, err := splitGlobals(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	if g.help || len(rest) == 0 {
		fmt.Print(cli.Help)
		if len(rest) == 0 && !g.help {
			return 2
		}
		return 0
	}
	command, cmdArgs := rest[0], rest[1:]
	if command == "version" {
		fmt.Println("kubectl-leash", cli.Version)
		return 0
	}

	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = g.kubeconfig
	overrides := &clientcmd.ConfigOverrides{CurrentContext: g.context}
	if g.namespace != "" {
		overrides.Context.Namespace = g.namespace
	}
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides)
	ns, _, err := cc.Namespace()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	cfg, err := cc.ClientConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	cfg.UserAgent = "kubectl-leash/" + cli.Version

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(leashv1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	env := &cli.Env{Client: c, Namespace: ns, All: g.all, Out: os.Stdout}
	if err := cli.Run(ctx, env, command, cmdArgs); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		if cli.IsUsage(err) {
			fmt.Fprintln(os.Stderr, "Run 'kubectl leash --help' for usage.")
			return 2
		}
		return 1
	}
	return 0
}
