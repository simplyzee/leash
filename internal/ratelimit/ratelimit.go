/*
Copyright 2026 simplyzee.
*/

// Package ratelimit counts calls over a sliding one-minute window, per
// AgentPolicy and limit, across gateway replicas.
//
// Each replica counts its own calls in one-second buckets, sends its buckets
// to the other replicas every second, and checks a limit against its own
// counts plus the latest counts from each peer. A peer it hasn't heard from
// recently is assumed to be using an equal share of the limit, so with no
// peers reachable each replica allows limit ÷ replicas.
package ratelimit

import (
	"encoding/json"
	"math"
	"sync"
	"time"
)

const (
	window = 60 // seconds
	// PeerTTL is how long a peer's counts are used after they arrive.
	PeerTTL = 3 * time.Second
	// idle keys are dropped after this long with no counts.
	idleAfter = 2 * window * time.Second
)

// Key is a policy (namespace/name) and the limit being counted.
type Key struct {
	Policy string `json:"p"`
	Limit  string `json:"l"`
}

// buckets are one-second counts over the window, indexed by unix second % window.
type buckets struct {
	secs   [window]int64
	counts [window]int64
}

func (b *buckets) add(sec, n int64) {
	i := sec % window
	if b.secs[i] != sec {
		b.secs[i], b.counts[i] = sec, 0
	}
	b.counts[i] += n
}

// each calls f for every non-empty second in (now-window, now].
func (b *buckets) each(now int64, f func(sec, n int64)) {
	for i := range b.secs {
		if s := b.secs[i]; s > now-window && s <= now && b.counts[i] != 0 {
			f(s, b.counts[i])
		}
	}
}

type peer struct {
	at     time.Time
	counts map[Key]map[int64]int64
}

// Limiter is safe for concurrent use.
type Limiter struct {
	now func() time.Time

	mu    sync.Mutex
	local map[Key]*buckets
	last  map[Key]int64 // last second a key was counted, for pruning
	// peers holds each peer's latest counts by address; ready lists the peers
	// that are currently up, whether or not they've been heard from.
	peers map[string]*peer
	ready []string
}

// New returns a Limiter. now is time.Now if nil.
func New(now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{now: now, local: map[Key]*buckets{}, last: map[Key]int64{}, peers: map[string]*peer{}}
}

// Result is the outcome of a check.
type Result struct {
	OK bool
	// Used is the count over the last minute, across replicas.
	Used int64
	// Allowed is the limit this replica applied: the full limit when every
	// ready peer has been heard from, a share of it otherwise.
	Allowed int64
	// RetryAfter is how long until the window has room, when not OK.
	RetryAfter time.Duration
}

// Take counts n against the limit if it fits, for limits checked before a call.
func (l *Limiter) Take(k Key, limit, n int64) Result {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	r := l.check(k, limit, n, now)
	if r.OK {
		l.addLocked(k, n, now)
		r.Used += n
	}
	return r
}

// Full reports whether the window has already reached the limit, for limits
// counted after a call (tokens): it is OK while under the limit.
func (l *Limiter) Full(k Key, limit int64) Result {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.check(k, limit, 1, l.now())
}

// Add counts n, for limits counted after a call.
func (l *Limiter) Add(k Key, n int64) {
	if n <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.addLocked(k, n, l.now())
}

func (l *Limiter) addLocked(k Key, n int64, now time.Time) {
	b := l.local[k]
	if b == nil {
		b = &buckets{}
		l.local[k] = b
	}
	sec := now.Unix()
	b.add(sec, n)
	l.last[k] = sec
}

// check reports whether n more fits under the limit. Callers hold mu.
func (l *Limiter) check(k Key, limit, n int64, now time.Time) Result {
	sec := now.Unix()
	perSec := map[int64]int64{}
	var used int64
	count := func(s, c int64) { perSec[s] += c; used += c }
	if b := l.local[k]; b != nil {
		b.each(sec, count)
	}
	fresh := 0
	for _, addr := range l.ready {
		p := l.peers[addr]
		if p == nil || now.Sub(p.at) > PeerTTL {
			continue
		}
		fresh++
		for s, c := range p.counts[k] {
			if s > sec-window && s <= sec {
				count(s, c)
			}
		}
	}
	// Peers that are up but not heard from get an equal share.
	replicas := 1 + len(l.ready)
	allowed := limit
	if replicas > 1+fresh {
		allowed = int64(math.Ceil(float64(limit) * float64(1+fresh) / float64(replicas)))
	}
	r := Result{Used: used, Allowed: allowed}
	if used+n <= allowed {
		r.OK = true
		return r
	}
	// Wait until enough of the oldest counts leave the window.
	need, freed := used+n-allowed, int64(0)
	for s := sec - window + 1; s <= sec; s++ {
		freed += perSec[s]
		if freed >= need {
			r.RetryAfter = time.Duration(s+window-sec) * time.Second
			return r
		}
	}
	r.RetryAfter = window * time.Second
	return r
}

// SetPeers sets the addresses of the other replicas that are up.
func (l *Limiter) SetPeers(addrs []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ready = append(l.ready[:0], addrs...)
	keep := map[string]bool{}
	for _, a := range addrs {
		keep[a] = true
	}
	for a := range l.peers {
		if !keep[a] {
			delete(l.peers, a)
		}
	}
}

// snapshot is what replicas send each other: per key, counts by unix second.
type snapshot struct {
	Counts []snapshotKey `json:"counts"`
}

type snapshotKey struct {
	Key
	Secs map[int64]int64 `json:"s"`
}

// Snapshot returns this replica's counts in the window, to send to peers.
// It also drops keys that have been idle for a while.
func (l *Limiter) Snapshot() ([]byte, error) {
	l.mu.Lock()
	sec := l.now().Unix()
	var s snapshot
	for k, b := range l.local {
		if sec-l.last[k] > int64(idleAfter/time.Second) {
			delete(l.local, k)
			delete(l.last, k)
			continue
		}
		m := map[int64]int64{}
		b.each(sec, func(s, n int64) { m[s] = n })
		if len(m) > 0 {
			s.Counts = append(s.Counts, snapshotKey{Key: k, Secs: m})
		}
	}
	l.mu.Unlock()
	return json.Marshal(s)
}

// MaxSnapshot bounds a snapshot read from a peer.
const MaxSnapshot = 4 << 20

// Merge stores a peer's snapshot, replacing its previous one.
func (l *Limiter) Merge(addr string, data []byte) error {
	var s snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	p := &peer{counts: make(map[Key]map[int64]int64, len(s.Counts))}
	for _, c := range s.Counts {
		p.counts[c.Key] = c.Secs
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	p.at = l.now()
	l.peers[addr] = p
	return nil
}
