/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyzee/leash/internal/ratelimit"
)

const (
	// PeerAudience is the audience of the service account tokens replicas
	// present to each other.
	PeerAudience = "leash-gateway-peers"
	// PeerPath is where replicas send their rate limit counts.
	PeerPath = "/peer/counts"
	// peerReviewTTL is how long a reviewed token is trusted without asking again.
	peerReviewTTL = 5 * time.Minute
)

// Peers shares rate limit counts with the gateway's other replicas. Every
// second it finds the replicas that are ready (pods in its namespace with its
// labels), and sends each one this replica's counts, authenticated with a
// projected service account token that the receiver checks with a TokenReview.
type Peers struct {
	Limiter *ratelimit.Limiter
	// Reader lists the gateway's pods (the manager's cache).
	Reader    client.Reader
	Namespace string
	Selector  labels.Selector
	SelfIP    string
	Port      int
	// TokenFile is the projected token, with audience PeerAudience.
	TokenFile string
	// Reviewer checks peers' tokens; Username is the service account they
	// must belong to (system:serviceaccount:<namespace>:<name>).
	Reviewer client.Client
	Username string
	HTTP     *http.Client
	Log      logr.Logger

	mu       sync.Mutex
	reviewed map[[32]byte]time.Time
}

// Run sends counts every interval until ctx is done.
func (p *Peers) Run(ctx context.Context, interval time.Duration) {
	if p.HTTP == nil {
		p.HTTP = &http.Client{Timeout: interval}
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.sync(ctx)
		}
	}
}

func (p *Peers) sync(ctx context.Context) {
	addrs, err := p.ready(ctx)
	if err != nil {
		p.Log.Error(err, "listing gateway replicas")
		return
	}
	p.Limiter.SetPeers(addrs)
	if len(addrs) == 0 {
		return
	}
	snap, err := p.Limiter.Snapshot()
	if err != nil {
		p.Log.Error(err, "encoding rate limit counts")
		return
	}
	token, err := os.ReadFile(p.TokenFile)
	if err != nil {
		p.Log.Error(err, "reading the peer token; replicas fall back to splitting rate limits")
		return
	}
	bearer := "Bearer " + strings.TrimSpace(string(token))
	var wg sync.WaitGroup
	for _, a := range addrs {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			if err := p.send(ctx, addr, bearer, snap); err != nil {
				p.Log.V(1).Info("sending rate limit counts failed", "peer", addr, "error", err.Error())
			}
		}(a)
	}
	wg.Wait()
}

func (p *Peers) send(ctx context.Context, addr, bearer string, snap []byte) error {
	url := "http://" + net.JoinHostPort(addr, strconv.Itoa(p.Port)) + PeerPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(snap))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("peer answered %s", resp.Status)
	}
	return nil
}

// ready lists the IPs of the other replicas that are ready.
func (p *Peers) ready(ctx context.Context) ([]string, error) {
	pods := &corev1.PodList{}
	if err := p.Reader.List(ctx, pods, client.InNamespace(p.Namespace), client.MatchingLabelsSelector{Selector: p.Selector}); err != nil {
		return nil, err
	}
	var out []string
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || pod.Status.PodIP == "" || pod.Status.PodIP == p.SelfIP || !podReady(pod) {
			continue
		}
		out = append(out, pod.Status.PodIP)
	}
	return out, nil
}

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// ServeHTTP receives a peer's counts.
func (p *Peers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != PeerPath || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		http.Error(w, "missing token", http.StatusUnauthorized)
		return
	}
	if err := p.authenticate(r.Context(), token); err != nil {
		p.Log.Info("refused rate limit counts", "from", r.RemoteAddr, "reason", err.Error())
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, ratelimit.MaxSnapshot+1))
	if err != nil || len(body) > ratelimit.MaxSnapshot {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	if err := p.Limiter.Merge(ip, body); err != nil {
		http.Error(w, "bad counts", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (p *Peers) authenticate(ctx context.Context, token string) error {
	sum := sha256.Sum256([]byte(token))
	now := time.Now()
	p.mu.Lock()
	if exp, ok := p.reviewed[sum]; ok && now.Before(exp) {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	tr := &authnv1.TokenReview{Spec: authnv1.TokenReviewSpec{Token: token, Audiences: []string{PeerAudience}}}
	if err := p.Reviewer.Create(ctx, tr); err != nil {
		return fmt.Errorf("token review: %w", err)
	}
	if !tr.Status.Authenticated {
		return fmt.Errorf("token not authenticated: %s", tr.Status.Error)
	}
	if tr.Status.User.Username != p.Username {
		return fmt.Errorf("token belongs to %s, not %s", tr.Status.User.Username, p.Username)
	}
	audOK := false
	for _, a := range tr.Status.Audiences {
		audOK = audOK || a == PeerAudience
	}
	if !audOK {
		return fmt.Errorf("token is not for audience %s", PeerAudience)
	}
	p.mu.Lock()
	if p.reviewed == nil || len(p.reviewed) > 1000 {
		p.reviewed = map[[32]byte]time.Time{}
	}
	p.reviewed[sum] = now.Add(peerReviewTTL)
	p.mu.Unlock()
	return nil
}
