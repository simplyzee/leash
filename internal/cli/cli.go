/*
Copyright 2026 simplyzee.
*/

// Package cli implements kubectl leash: a kubectl plugin for the day-to-day
// Leash tasks (what are my agents doing, stop one now, approve a tool call).
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/money"
)

// Version is set at build time.
var Version = "dev"

// Env is what a command runs against.
type Env struct {
	Client    client.Client
	Namespace string // from --namespace or the kubeconfig context
	All       bool   // --all-namespaces
	Out       io.Writer
	Now       func() time.Time
	// PollInterval for --wait; 1s if zero.
	PollInterval time.Duration
	// WhoAmI is the Kubernetes user name, recorded as a ToolApproval's
	// decidedBy. By default, asked of the API server (a SelfSubjectReview).
	WhoAmI func(ctx context.Context) (string, error)
}

// UsageError is a mistake in the command line.
type UsageError struct{ msg string }

func (e *UsageError) Error() string { return e.msg }

func usagef(format string, args ...interface{}) error {
	return &UsageError{fmt.Sprintf(format, args...)}
}

// Help is the plugin's usage text.
const Help = `kubectl leash: guardrails for AI agents.

Usage:
  kubectl leash status                     Policies, today's tokens, running agents, pending approvals
  kubectl leash runs [--policy P]          What each agent pod did (AgentRuns)
  kubectl leash approvals                  Tool calls waiting for a human
  kubectl leash approve NAME [--reason R]  Let a held tool call through
  kubectl leash deny NAME [--reason R]     Refuse a held tool call
  kubectl leash freeze POLICY              Kill switch: cut all egress for the policy's agents
                                           (--scale-to-zero also stops their Deployments/StatefulSets)
  kubectl leash unfreeze POLICY            Release the kill switch
  kubectl leash version

Flags (any command):
  -n, --namespace NS       Namespace (default: the current context's)
  -A, --all-namespaces     All namespaces (status, runs, approvals)
      --context NAME       Kubeconfig context
      --kubeconfig PATH    Kubeconfig file

freeze and unfreeze wait for the operator to confirm (--wait=false to skip, --timeout 60s).
`

// Run runs one command. args are what follows the command name, global flags removed.
func Run(ctx context.Context, env *Env, command string, args []string) error {
	if env.Now == nil {
		env.Now = time.Now
	}
	switch command {
	case "status":
		return env.status(ctx, args)
	case "runs":
		return env.runs(ctx, args)
	case "approvals":
		return env.approvals(ctx, args)
	case "approve":
		return env.decide(ctx, args, leashv1alpha1.DecisionApproved)
	case "deny":
		return env.decide(ctx, args, leashv1alpha1.DecisionDenied)
	case "freeze":
		return env.setFrozen(ctx, args, true)
	case "unfreeze":
		return env.setFrozen(ctx, args, false)
	default:
		return usagef("unknown command %q", command)
	}
}

func (env *Env) listOpts() []client.ListOption {
	if env.All {
		return nil
	}
	return []client.ListOption{client.InNamespace(env.Namespace)}
}

func (env *Env) table() *tabwriter.Writer {
	return tabwriter.NewWriter(env.Out, 0, 4, 3, ' ', 0)
}

func (env *Env) noneFound(kind string) {
	if env.All {
		fmt.Fprintf(env.Out, "No %s found.\n", kind)
	} else {
		fmt.Fprintf(env.Out, "No %s found in namespace %s.\n", kind, env.Namespace)
	}
}

// parse parses a command's own flags, allowing them before or after positional args.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usagef("%v", err)
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// ---- status ----

func (env *Env) status(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	if pos, err := parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return usagef("status takes no arguments")
	}

	var policies leashv1alpha1.AgentPolicyList
	if err := env.Client.List(ctx, &policies, env.listOpts()...); err != nil {
		return err
	}
	if len(policies.Items) == 0 {
		env.noneFound("AgentPolicies")
		return nil
	}
	var runs leashv1alpha1.AgentRunList
	if err := env.Client.List(ctx, &runs, env.listOpts()...); err != nil && !meta.IsNoMatchError(err) {
		return err
	}
	var approvals leashv1alpha1.ToolApprovalList
	if err := env.Client.List(ctx, &approvals, env.listOpts()...); err != nil && !meta.IsNoMatchError(err) {
		return err
	}
	running := map[types.NamespacedName]int{}
	for _, r := range runs.Items {
		if r.Status.Phase != leashv1alpha1.RunCompleted {
			running[types.NamespacedName{Namespace: r.Namespace, Name: r.Spec.Policy}]++
		}
	}
	pending := map[types.NamespacedName]int{}
	for _, a := range approvals.Items {
		if env.isPending(&a) {
			pending[types.NamespacedName{Namespace: a.Namespace, Name: a.Spec.Policy}]++
		}
	}

	sortByNamespaceName(policies.Items, func(p leashv1alpha1.AgentPolicy) (string, string) { return p.Namespace, p.Name })
	today := env.Now().UTC().Format("2006-01-02")
	w := env.table()
	header := "NAME\tPHASE\tBACKEND\tTOKENS TODAY\tAGENTS\tAPPROVALS\tNOTES"
	if env.All {
		header = "NAMESPACE\t" + header
	}
	fmt.Fprintln(w, header)
	for _, p := range policies.Items {
		key := types.NamespacedName{Namespace: p.Namespace, Name: p.Name}
		row := []string{p.Name, dash(p.Status.Phase), dash(p.Status.Backend), tokens(&p, today),
			strconv.Itoa(running[key]), countOrDash(pending[key], "pending"), env.notes(&p)}
		if env.All {
			row = append([]string{p.Namespace}, row...)
		}
		fmt.Fprintln(w, strings.Join(row, "\t"))
	}
	return w.Flush()
}

// tokens shows today's tokens, and spend when there is any or a cost budget:
// "1.2M / 2M (60%), $18.42 / $25.00 (74%)".
func tokens(p *leashv1alpha1.AgentPolicy, today string) string {
	var used, spent int64
	if u := p.Status.Usage; u != nil && u.Day == today {
		used, spent = u.TotalTokens, u.CostMicros
	}
	if p.Spec.Models == nil {
		return "-"
	}
	out := human(used)
	if b := p.Spec.Models.DailyTokenBudget; b != nil && *b > 0 {
		out = fmt.Sprintf("%s / %s (%d%%)", human(used), human(*b), used*100 / *b)
	}
	if c, err := money.ParseUSD(p.Spec.Models.DailyCostBudget); err == nil && c > 0 {
		out += fmt.Sprintf(", $%s / $%s (%d%%)", money.FormatUSD(spent), money.FormatUSD(c), spent*100/c)
	} else if spent > 0 {
		out += ", $" + money.FormatUSD(spent)
	}
	return out
}

func (env *Env) notes(p *leashv1alpha1.AgentPolicy) string {
	var out []string
	if p.Status.Phase == leashv1alpha1.PhaseFrozen && p.Status.FrozenAt != nil {
		out = append(out, "frozen since "+p.Status.FrozenAt.UTC().Format("2006-01-02 15:04Z"))
	}
	if n := len(p.Status.ScaledDown); n > 0 {
		out = append(out, fmt.Sprintf("%d workload(s) scaled to zero", n))
	}
	if u := p.Status.Usage; u != nil && u.Exhausted && u.Day == env.Now().UTC().Format("2006-01-02") {
		out = append(out, "budget spent")
	}
	if rl := p.Status.RateLimited; rl != nil {
		if ago := env.Now().Sub(rl.LastTime.Time); ago < 10*time.Minute {
			out = append(out, fmt.Sprintf("rate limited %s ago (%s)", ago.Round(time.Second), rl.Limit))
		}
	}
	if c := meta.FindStatusCondition(p.Status.Conditions, leashv1alpha1.ConditionDegraded); c != nil && c.Status == "True" {
		out = append(out, "degraded: "+c.Message)
	}
	if c := meta.FindStatusCondition(p.Status.Conditions, leashv1alpha1.ConditionEgressWidened); c != nil && c.Status == "True" {
		out = append(out, "widened: "+c.Message)
	}
	if c := meta.FindStatusCondition(p.Status.Conditions, leashv1alpha1.ConditionReady); c != nil && c.Status == "False" {
		out = append(out, c.Message)
	}
	return strings.Join(out, "; ")
}

// ---- runs ----

func (env *Env) runs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("runs", flag.ContinueOnError)
	policy := fs.String("policy", "", "only runs under this AgentPolicy")
	if pos, err := parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return usagef("runs takes no arguments (use --policy to filter)")
	}
	opts := env.listOpts()
	if *policy != "" {
		opts = append(opts, client.MatchingLabels{"leash.simplyzee.dev/policy": *policy})
	}
	var list leashv1alpha1.AgentRunList
	if err := env.Client.List(ctx, &list, opts...); err != nil {
		return err
	}
	if len(list.Items) == 0 {
		env.noneFound("AgentRuns")
		return nil
	}
	items := list.Items
	sort.SliceStable(items, func(i, j int) bool { return lastActivity(&items[i]).After(lastActivity(&items[j])) })
	now := env.Now()
	w := env.table()
	header := "POD\tPOLICY\tPHASE\tTOKENS\tMODEL CALLS\tTOOL CALLS\tDENIED\tAPPROVED\tLAST ACTIVITY\tLAST DENIAL"
	if env.All {
		header = "NAMESPACE\t" + header
	}
	fmt.Fprintln(w, header)
	for i := range items {
		r := &items[i]
		st := r.Status
		denial := "-"
		if d := st.LastDenial; d != nil {
			denial = truncate(strings.TrimSpace(d.Target+": "+d.Reason), 60)
		}
		row := []string{r.Spec.Pod, r.Spec.Policy, dash(st.Phase), runTokens(st),
			strconv.FormatInt(st.ModelCalls, 10), strconv.FormatInt(st.ToolCalls, 10), strconv.FormatInt(st.Denied, 10),
			fmt.Sprintf("%d/%d", st.Approvals.Approved, st.Approvals.Requested), ago(now, st.LastActivity), denial}
		if env.All {
			row = append([]string{r.Namespace}, row...)
		}
		fmt.Fprintln(w, strings.Join(row, "\t"))
	}
	return w.Flush()
}

func lastActivity(r *leashv1alpha1.AgentRun) time.Time {
	if r.Status.LastActivity != nil {
		return r.Status.LastActivity.Time
	}
	return r.CreationTimestamp.Time
}

// ---- approvals ----

func (env *Env) isPending(a *leashv1alpha1.ToolApproval) bool {
	return a.Spec.Decision == "" && (a.Spec.ExpiresAt == nil || a.Spec.ExpiresAt.After(env.Now()))
}

func (env *Env) approvals(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("approvals", flag.ContinueOnError)
	all := fs.Bool("all", false, "include decided and expired approvals")
	if pos, err := parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return usagef("approvals takes no arguments")
	}
	var list leashv1alpha1.ToolApprovalList
	if err := env.Client.List(ctx, &list, env.listOpts()...); err != nil {
		return err
	}
	var items []leashv1alpha1.ToolApproval
	for _, a := range list.Items {
		if *all || env.isPending(&a) {
			items = append(items, a)
		}
	}
	if len(items) == 0 {
		if *all {
			env.noneFound("ToolApprovals")
		} else if env.All {
			fmt.Fprintln(env.Out, "No tool calls are waiting for approval.")
		} else {
			fmt.Fprintf(env.Out, "No tool calls are waiting for approval in namespace %s.\n", env.Namespace)
		}
		return nil
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].CreationTimestamp.Before(&items[j].CreationTimestamp) })
	now := env.Now()
	w := env.table()
	header := "NAME\tPOD\tTOOL\tARGUMENTS\tWAITING\tSTATE"
	if env.All {
		header = "NAMESPACE\t" + header
	}
	fmt.Fprintln(w, header)
	for _, a := range items {
		state := "Pending"
		if a.Spec.ExpiresAt != nil {
			state = "expires in " + until(now, a.Spec.ExpiresAt)
		}
		switch {
		case a.Spec.Decision != "":
			state = a.Spec.Decision
		case !env.isPending(&a):
			state = "Expired"
		}
		row := []string{a.Name, a.Spec.Pod, a.Spec.Server + "/" + a.Spec.Tool, dash(truncate(compactJSON(a.Spec.Arguments), 60)),
			ago(now, &a.CreationTimestamp), state}
		if env.All {
			row = append([]string{a.Namespace}, row...)
		}
		fmt.Fprintln(w, strings.Join(row, "\t"))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if !*all {
		fmt.Fprintln(env.Out, "\nkubectl leash approve NAME   or   kubectl leash deny NAME --reason \"...\"")
	}
	return nil
}

func (env *Env) decide(ctx context.Context, args []string, decision string) error {
	verb := "approve"
	if decision == leashv1alpha1.DecisionDenied {
		verb = "deny"
	}
	fs := flag.NewFlagSet(verb, flag.ContinueOnError)
	reason := fs.String("reason", "", "why (shown to the agent when denying)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("%s takes one ToolApproval name (see kubectl leash approvals)", verb)
	}
	key := types.NamespacedName{Namespace: env.Namespace, Name: strings.TrimPrefix(pos[0], "toolapproval.leash.simplyzee.dev/")}
	a := &leashv1alpha1.ToolApproval{}
	if err := env.Client.Get(ctx, key, a); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("no ToolApproval %s in namespace %s", key.Name, key.Namespace)
		}
		return err
	}
	if a.Spec.Decision != "" {
		return fmt.Errorf("%s was already %s", key.Name, strings.ToLower(a.Spec.Decision))
	}
	if !env.isPending(a) {
		return fmt.Errorf("%s has expired: the agent's call was already refused", key.Name)
	}
	who, err := env.whoAmI(ctx)
	if err != nil {
		return fmt.Errorf("finding your Kubernetes user name for decidedBy: %w", err)
	}
	r := *reason
	if r == "" {
		r = fmt.Sprintf("%s by %s via kubectl leash", strings.ToLower(decision), who)
	}
	now := metav1.NewTime(env.Now().UTC().Truncate(time.Second))
	patch, _ := json.Marshal(map[string]interface{}{"spec": map[string]interface{}{
		"decision": decision, "reason": r, "decidedBy": who, "decidedAt": now}})
	if err := env.Client.Patch(ctx, a, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return err
	}
	fmt.Fprintf(env.Out, "%s %s/%s for %s (%s)\n", decision, a.Spec.Server, a.Spec.Tool, a.Spec.Pod, key.Name)
	return nil
}

// whoAmI is the user name the API server knows the caller by, so decidedBy
// matches what Leash's admission policy checks.
func (env *Env) whoAmI(ctx context.Context) (string, error) {
	if env.WhoAmI != nil {
		return env.WhoAmI(ctx)
	}
	review := &authenticationv1.SelfSubjectReview{}
	if err := env.Client.Create(ctx, review); err != nil {
		return "", err
	}
	if review.Status.UserInfo.Username == "" {
		return "", errors.New("the API server returned no user name")
	}
	return review.Status.UserInfo.Username, nil
}

// ---- freeze ----

func (env *Env) setFrozen(ctx context.Context, args []string, frozen bool) error {
	verb := "unfreeze"
	if frozen {
		verb = "freeze"
	}
	fs := flag.NewFlagSet(verb, flag.ContinueOnError)
	wait := fs.Bool("wait", true, "wait for the operator to confirm")
	timeout := fs.Duration("timeout", 60*time.Second, "how long to wait")
	var scale *bool
	if frozen {
		scale = fs.Bool("scale-to-zero", false, "also scale the agents' Deployments and StatefulSets to zero")
	}
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("%s takes one AgentPolicy name", verb)
	}
	key := types.NamespacedName{Namespace: env.Namespace, Name: strings.TrimPrefix(pos[0], "agentpolicy.leash.simplyzee.dev/")}
	p := &leashv1alpha1.AgentPolicy{}
	if err := env.Client.Get(ctx, key, p); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("no AgentPolicy %s in namespace %s", key.Name, key.Namespace)
		}
		return err
	}
	spec := map[string]interface{}{"frozen": frozen}
	if scale != nil && *scale {
		spec["onFreeze"] = map[string]bool{"scaleToZero": true}
	}
	if p.Spec.Frozen != frozen || len(spec) > 1 {
		patch, _ := json.Marshal(map[string]interface{}{"spec": spec})
		if err := env.Client.Patch(ctx, p, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return err
		}
	}
	want := leashv1alpha1.PhaseEnforced
	if frozen {
		want = leashv1alpha1.PhaseFrozen
	}
	if !*wait {
		fmt.Fprintf(env.Out, "AgentPolicy %s: %s requested\n", key.Name, verb)
		return nil
	}

	interval := env.PollInterval
	if interval == 0 {
		interval = time.Second
	}
	deadline := env.Now().Add(*timeout)
	for {
		if err := env.Client.Get(ctx, key, p); err != nil {
			return err
		}
		if p.Status.Phase == want && p.Status.ObservedGeneration >= p.Generation {
			break
		}
		if p.Status.Phase == leashv1alpha1.PhaseError && p.Status.ObservedGeneration >= p.Generation {
			return fmt.Errorf("AgentPolicy %s is in Error: %s", key.Name, env.notes(p))
		}
		if !env.Now().Before(deadline) {
			return fmt.Errorf("timed out after %s waiting for AgentPolicy %s to be %s (phase %s); is the Leash operator running?",
				*timeout, key.Name, want, dash(p.Status.Phase))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}

	if frozen {
		fmt.Fprintf(env.Out, "AgentPolicy %s is Frozen: all egress from its agents is denied (%s network policy).\n", key.Name, dash(p.Status.Backend))
		for _, w := range p.Status.ScaledDown {
			fmt.Fprintf(env.Out, "%s %s scaled to zero (%d replicas to restore on unfreeze).\n", w.Kind, w.Name, w.Replicas)
		}
	} else {
		fmt.Fprintf(env.Out, "AgentPolicy %s is Enforced again: egress restored to its allowlist.\n", key.Name)
	}
	return env.reportIdentities(ctx, key, frozen)
}

// reportIdentities says what happened to Vault credentials tied to the policy.
func (env *Env) reportIdentities(ctx context.Context, policy types.NamespacedName, frozen bool) error {
	var ids leashv1alpha1.AgentIdentityList
	if err := env.Client.List(ctx, &ids, client.InNamespace(policy.Namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	for _, id := range ids.Items {
		if id.Spec.PolicyRef == nil || id.Spec.PolicyRef.Name != policy.Name || id.Spec.Vault == nil {
			continue
		}
		switch {
		case frozen && id.Status.Phase == leashv1alpha1.PhaseFrozen:
			fmt.Fprintf(env.Out, "AgentIdentity %s is Frozen: its Vault entity is disabled, so tokens it already issued are rejected.\n", id.Name)
		case frozen:
			fmt.Fprintf(env.Out, "AgentIdentity %s: its Vault entity will be disabled when the operator reconciles it (phase %s).\n", id.Name, dash(id.Status.Phase))
		case id.Status.Phase == leashv1alpha1.PhaseActive:
			fmt.Fprintf(env.Out, "AgentIdentity %s is Active: its Vault entity is enabled again.\n", id.Name)
		default:
			fmt.Fprintf(env.Out, "AgentIdentity %s: its Vault entity will be re-enabled when the operator reconciles it (phase %s).\n", id.Name, dash(id.Status.Phase))
		}
	}
	return nil
}

// ---- formatting ----

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func countOrDash(n int, word string) string {
	if n == 0 {
		return "-"
	}
	return fmt.Sprintf("%d %s", n, word)
}

// human formats a count: 950, 12.3k, 4.5M.
func human(n int64) string {
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e3), ".0") + "k"
	default:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
	}
}

func duration(d time.Duration) string {
	switch {
	case d < 0:
		d = 0
		fallthrough
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func ago(now time.Time, t *metav1.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return duration(now.Sub(t.Time)) + " ago"
}

func until(now time.Time, t *metav1.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return duration(t.Sub(now))
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func compactJSON(s string) string {
	if s == "" {
		return ""
	}
	var v interface{}
	if json.Unmarshal([]byte(s), &v) != nil {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return s
	}
	return string(b)
}

func sortByNamespaceName[T any](items []T, key func(T) (string, string)) {
	sort.SliceStable(items, func(i, j int) bool {
		ni, ai := key(items[i])
		nj, aj := key(items[j])
		if ni != nj {
			return ni < nj
		}
		return ai < aj
	})
}

// IsUsage reports whether err is a command-line mistake.
func IsUsage(err error) bool {
	var u *UsageError
	return errors.As(err, &u)
}

func runTokens(st leashv1alpha1.AgentRunStatus) string {
	if st.CostMicros > 0 {
		return human(st.Tokens.Total) + ", $" + money.FormatUSD(st.CostMicros)
	}
	return human(st.Tokens.Total)
}
