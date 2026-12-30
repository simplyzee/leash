/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	leashv1 "github.com/simplyzee/leash/api/v1"
	"github.com/simplyzee/leash/internal/audit"
	"github.com/simplyzee/leash/internal/vault"
)

// TokenVault is the part of the Vault client the token sweeper uses.
type TokenVault interface {
	ListAccessors(ctx context.Context) ([]string, error)
	LookupAccessor(ctx context.Context, accessor string) (vault.TokenInfo, error)
	RevokeAccessor(ctx context.Context, accessor string) error
}

// ReasonTokensRevoked is the event reason when a pod's Vault tokens are revoked.
const ReasonTokensRevoked = "VaultTokensRevoked"

// DefaultTokenGrace is how long a token whose pod Leash has never seen is
// kept, so a pod that logs in before the pod cache sees it isn't revoked.
const DefaultTokenGrace = 2 * time.Minute

// forgetPodsAfter is how long a pod is remembered after it was last seen:
// longer than a projected ServiceAccount token can be valid for.
const forgetPodsAfter = 48 * time.Hour

var tokensRevoked = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "leash_vault_tokens_revoked_total",
	Help: "Vault tokens revoked because their agent pod exited.",
}, []string{"namespace", "identity"})

func init() { metrics.Registry.MustRegister(tokensRevoked) }

// TokenSweeper revokes the Vault tokens of agent pods that have exited. It
// covers identities using the JWT auth method, whose roles record the pod's
// UID on each token. A token is revoked once its pod has finished, is being
// deleted, or is gone; a token whose pod Leash has never seen is given Grace
// first, since a new pod can log in before the pod cache knows about it.
type TokenSweeper struct {
	Client   client.Client
	Vault    TokenVault
	Recorder record.EventRecorder
	Audit    audit.Sink
	Log      logr.Logger
	Interval time.Duration
	Grace    time.Duration
	Now      func() time.Time
	// Pods, if set, tells the sweeper about every pod as the cache sees it,
	// so it knows pods that came and went between two sweeps.
	Pods PodInformer

	// tokens caches lookups by accessor, so each token is looked up once.
	tokens map[string]vault.TokenInfo

	mu sync.Mutex
	// seen records when pods were last seen, in any phase: one that
	// disappears has been deleted. Kept for forgetPodsAfter, so a pod's JWT
	// replayed after it's gone is still recognised.
	seen map[types.UID]time.Time
	// watched holds the <namespace>/<serviceaccount> of JWT identities: only
	// their pods can hold the roles' tokens, so only they are recorded in seen.
	watched map[string]bool
	// unwatched holds pods of other ServiceAccounts for a short while. Their
	// identity may have become ready since the last sweep, in which case the
	// next one moves them to seen.
	unwatched map[types.UID]unwatchedPod
}

type unwatchedPod struct {
	account string // <namespace>/<serviceaccount>
	last    time.Time
}

// PodInformer is the part of the cache's pod informer the sweeper uses.
type PodInformer interface {
	AddEventHandler(handler toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error)
}

func (s *TokenSweeper) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *TokenSweeper) init() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = map[types.UID]time.Time{}
		s.watched = map[string]bool{}
		s.unwatched = map[types.UID]unwatchedPod{}
	}
	if s.tokens == nil {
		s.tokens = map[string]vault.TokenInfo{}
	}
}

// notePod records a pod the informer reported: in seen if it runs as a JWT
// identity's ServiceAccount, otherwise in unwatched until a sweep has checked
// the identities again.
func (s *TokenSweeper) notePod(obj interface{}) {
	if t, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = t.Obj
	}
	p, ok := obj.(*corev1.Pod)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	account := p.Namespace + "/" + p.Spec.ServiceAccountName
	if s.watched[account] {
		s.seen[p.UID] = s.now()
		return
	}
	s.unwatched[p.UID] = unwatchedPod{account: account, last: s.now()}
}

// setWatched replaces the watched ServiceAccounts, moves their pods from
// unwatched to seen, and forgets the other unwatched pods once they are older
// than a sweep and the grace period.
func (s *TokenSweeper) setWatched(watched map[string]bool, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.watched = watched
	for uid, p := range s.unwatched {
		switch {
		case watched[p.account]:
			s.seen[uid] = p.last
			delete(s.unwatched, uid)
		case now.Sub(p.last) > s.Interval+s.Grace:
			delete(s.unwatched, uid)
		}
	}
}

// NeedLeaderElection makes the sweeper run on the leader only.
func (s *TokenSweeper) NeedLeaderElection() bool { return true }

// Start sweeps every Interval until ctx ends.
func (s *TokenSweeper) Start(ctx context.Context) error {
	if err := s.watchPods(); err != nil {
		return err
	}
	t := time.NewTicker(s.Interval)
	defer t.Stop()
	for {
		if err := s.Sweep(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error(err, "Vault token sweep failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

type jwtIdentity struct {
	id   *leashv1.AgentIdentity
	role string
}

// Sweep revokes the tokens of exited pods once.
func (s *TokenSweeper) Sweep(ctx context.Context) error {
	s.init()
	now := s.now()

	// Identities using JWT auth, by Vault role.
	var ids leashv1.AgentIdentityList
	if err := s.Client.List(ctx, &ids); err != nil {
		return err
	}
	roles := map[string]jwtIdentity{}
	for i := range ids.Items {
		id := &ids.Items[i]
		if v := id.Status.Vault; v != nil && v.AuthMethod == AuthMethodJWT && v.Role != "" {
			roles[v.Role] = jwtIdentity{id: id, role: v.Role}
		}
	}
	watched := map[string]bool{}
	for _, j := range roles {
		watched[j.id.Namespace+"/"+j.id.Spec.ServiceAccountName] = true
	}
	s.setWatched(watched, now)
	if len(roles) == 0 {
		return nil
	}

	// Pods in those identities' namespaces, by UID.
	pods := map[types.UID]*corev1.Pod{}
	listed := map[string]bool{}
	for _, j := range roles {
		ns := j.id.Namespace
		if listed[ns] {
			continue
		}
		listed[ns] = true
		var pl corev1.PodList
		if err := s.Client.List(ctx, &pl, client.InNamespace(ns)); err != nil {
			return err
		}
		s.mu.Lock()
		for i := range pl.Items {
			p := &pl.Items[i]
			pods[p.UID] = p
			s.seen[p.UID] = now
		}
		s.mu.Unlock()
	}

	// Tokens: look up the new ones, forget the ones that are gone.
	accessors, err := s.Vault.ListAccessors(ctx)
	if err != nil {
		return err
	}
	current := make(map[string]bool, len(accessors))
	for _, a := range accessors {
		current[a] = true
		if _, ok := s.tokens[a]; ok {
			continue
		}
		info, err := s.Vault.LookupAccessor(ctx, a)
		if errors.Is(err, vault.ErrTokenGone) {
			continue
		}
		if err != nil {
			return err
		}
		s.tokens[a] = info
	}
	for a := range s.tokens {
		if !current[a] {
			delete(s.tokens, a)
		}
	}

	// Revoke the tokens of exited pods.
	type podKey struct {
		role string
		uid  types.UID
	}
	revoked := map[podKey][]string{}
	podNames := map[podKey]string{}
	reasons := map[podKey]string{}
	var errs []error
	for a, info := range s.tokens {
		j, ok := roles[info.Meta["role"]]
		uid := types.UID(info.Meta[vault.MetaPodUID])
		if !ok || uid == "" {
			continue
		}
		p := pods[uid]
		var why string
		switch {
		case p != nil && podExited(p):
			why = "exited"
		case p == nil && s.wasSeen(uid):
			why = "deleted"
		case p == nil && !info.Created.IsZero() && now.Sub(info.Created) > s.Grace:
			why = "not found"
		default:
			continue
		}
		if err := s.Vault.RevokeAccessor(ctx, a); err != nil {
			errs = append(errs, fmt.Errorf("revoking token of pod %s: %w", info.Meta[vault.MetaPodName], err))
			continue
		}
		delete(s.tokens, a)
		k := podKey{j.role, uid}
		revoked[k] = append(revoked[k], a)
		podNames[k] = info.Meta[vault.MetaPodName]
		reasons[k] = why
	}

	for k, accs := range revoked {
		j := roles[k.role]
		tokensRevoked.WithLabelValues(j.id.Namespace, j.id.Name).Add(float64(len(accs)))
		msg := fmt.Sprintf("Revoked %d Vault token(s) of pod %s, which %s", len(accs), podNames[k], reasonText(reasons[k]))
		s.Log.Info("revoked Vault tokens of an exited pod", "identity", j.id.Namespace+"/"+j.id.Name,
			"pod", podNames[k], "reason", reasons[k], "tokens", len(accs))
		if s.Recorder != nil {
			s.Recorder.Event(j.id, corev1.EventTypeNormal, ReasonTokensRevoked, msg)
		}
		if s.Audit != nil {
			policy := ""
			if j.id.Spec.PolicyRef != nil {
				policy = j.id.Spec.PolicyRef.Name
			}
			s.Audit.Record(audit.Event{Source: "operator", Action: audit.ActionRevokeTokens,
				Namespace: j.id.Namespace, Policy: policy, Pod: podNames[k], Reason: msg})
		}
	}

	// Forget pods long gone: any JWT they had has expired by now.
	s.mu.Lock()
	for uid, last := range s.seen {
		if now.Sub(last) > forgetPodsAfter {
			delete(s.seen, uid)
		}
	}
	s.mu.Unlock()
	return errors.Join(errs...)
}

// podExited reports whether a pod has finished or is being deleted.
func podExited(p *corev1.Pod) bool {
	return p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

func reasonText(why string) string {
	switch why {
	case "exited":
		return "has finished or is being deleted"
	case "deleted":
		return "was deleted"
	}
	return "no longer exists"
}

func (s *TokenSweeper) wasSeen(uid types.UID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.seen[uid].IsZero()
}

// watchPods has the informer report pods to notePod.
func (s *TokenSweeper) watchPods() error {
	s.init()
	if s.Pods == nil {
		return nil
	}
	if _, err := s.Pods.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    s.notePod,
		UpdateFunc: func(_, obj interface{}) { s.notePod(obj) },
		DeleteFunc: s.notePod,
	}); err != nil {
		return fmt.Errorf("watching pods: %w", err)
	}
	return nil
}
