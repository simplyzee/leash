/*
Copyright 2026 simplyzee.
*/

package ratelimit

import (
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock                   { return &clock{t: time.Unix(1_800_000_000, 0)} }
func key(limit string) Key               { return Key{Policy: "agents/claude", Limit: limit} }
func mustOK(t *testing.T, r Result, ok bool) {
	t.Helper()
	if r.OK != ok {
		t.Fatalf("OK = %v, want %v (%+v)", r.OK, ok, r)
	}
}

func TestTakeSlidingWindow(t *testing.T) {
	c := newClock()
	l := New(c.now)
	k := key("toolCallsPerMinute")
	for i := 0; i < 3; i++ {
		mustOK(t, l.Take(k, 3, 1), true)
		c.advance(10 * time.Second)
	}
	r := l.Take(k, 3, 1)
	mustOK(t, r, false)
	// Calls at +0s, +10s, +20s; now +30s. The first leaves the window at +60s.
	if r.RetryAfter != 30*time.Second || r.Used != 3 {
		t.Fatalf("RetryAfter = %s, Used = %d; want 30s, 3", r.RetryAfter, r.Used)
	}
	c.advance(30 * time.Second)
	mustOK(t, l.Take(k, 3, 1), true)
	// Other keys and policies are separate.
	mustOK(t, l.Take(key("modelRequestsPerMinute"), 3, 1), true)
	mustOK(t, l.Take(Key{Policy: "agents/other", Limit: "toolCallsPerMinute"}, 3, 1), true)
}

func TestFullAndAdd(t *testing.T) {
	c := newClock()
	l := New(c.now)
	k := key("modelTokensPerMinute")
	mustOK(t, l.Full(k, 1000), true)
	l.Add(k, 999)
	mustOK(t, l.Full(k, 1000), true)
	l.Add(k, 5000) // a call can take it over
	r := l.Full(k, 1000)
	mustOK(t, r, false)
	if r.Used != 5999 || r.RetryAfter != 60*time.Second {
		t.Fatalf("%+v", r)
	}
	c.advance(60 * time.Second)
	mustOK(t, l.Full(k, 1000), true)
}

func TestPeersShareCounts(t *testing.T) {
	c := newClock()
	a, b := New(c.now), New(c.now)
	a.SetPeers([]string{"b"})
	b.SetPeers([]string{"a"})
	k := key("toolCallsPerMinute")
	if err := a.Merge("b", []byte(`{"counts":[]}`)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		mustOK(t, a.Take(k, 10, 1), true)
	}
	snap, err := a.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Merge("a", snap); err != nil {
		t.Fatal(err)
	}
	// b sees a's 6, so only 4 more fit, wherever they're made.
	for i := 0; i < 4; i++ {
		mustOK(t, b.Take(k, 10, 1), true)
	}
	r := b.Take(k, 10, 1)
	mustOK(t, r, false)
	if r.Allowed != 10 || r.Used != 10 {
		t.Fatalf("%+v", r)
	}
}

func TestUnheardPeersGetAShare(t *testing.T) {
	c := newClock()
	l := New(c.now)
	k := key("toolCallsPerMinute")
	l.SetPeers([]string{"b", "c"}) // up, never heard from
	for i := 0; i < 4; i++ {       // ceil(10 / 3)
		mustOK(t, l.Take(k, 10, 1), true)
	}
	r := l.Take(k, 10, 1)
	mustOK(t, r, false)
	if r.Allowed != 4 {
		t.Fatalf("Allowed = %d, want 4", r.Allowed)
	}

	// Hearing from b gives this replica b's share too.
	if err := l.Merge("b", []byte(`{"counts":[]}`)); err != nil {
		t.Fatal(err)
	}
	if r := l.Take(k, 10, 1); !r.OK || r.Allowed != 7 {
		t.Fatalf("%+v", r)
	}
	// b goes quiet: back to a share.
	c.advance(PeerTTL + time.Second)
	if r := l.Take(k, 10, 1); r.OK || r.Allowed != 4 {
		t.Fatalf("%+v", r)
	}
	// b and c go away entirely: the whole limit.
	l.SetPeers(nil)
	if r := l.Take(k, 10, 1); !r.OK || r.Allowed != 10 {
		t.Fatalf("%+v", r)
	}
}

func TestPeerCountsOutsideWindowIgnored(t *testing.T) {
	c := newClock()
	l := New(c.now)
	l.SetPeers([]string{"b"})
	k := key("toolCallsPerMinute")
	old := c.t.Unix() - 61
	if err := l.Merge("b", []byte(`{"counts":[{"p":"agents/claude","l":"toolCallsPerMinute","s":{"`+itoa(old)+`":100}}]}`)); err != nil {
		t.Fatal(err)
	}
	mustOK(t, l.Take(k, 1, 1), true)
}

func TestSnapshotPrunesIdleKeys(t *testing.T) {
	c := newClock()
	l := New(c.now)
	l.Add(key("toolCallsPerMinute"), 1)
	c.advance(idleAfter + time.Second)
	if _, err := l.Snapshot(); err != nil {
		t.Fatal(err)
	}
	if len(l.local) != 0 {
		t.Fatalf("idle key kept: %v", l.local)
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
