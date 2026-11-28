package player

import (
	"sync"
)

// Clock estimates the offset from the local clock to the controller's
// (DESIGN 6.2): offset = server - local, so server time = local + offset.
//
// The player sends ping{t} and the controller answers pong{t, server_ms}.
// A sample's round trip is rtt = now - t, and assuming the reply was made
// halfway, offset = server_ms - (t + rtt/2). Its error is at most rtt/2, so
// of a round of samples the one with the lowest rtt is kept.
type Clock struct {
	mu      sync.Mutex
	offset  int64
	synced  bool
	inRound bool
	best    Sample
	have    bool
}

// Sample is one ping/pong exchange.
type Sample struct {
	RTT    int64 // ms
	Offset int64 // ms, server minus local
}

// NewSample computes a sample from a ping sent at local time t, answered at
// serverMS and received at local time now. ok is false for a reply that
// arrived before it was sent (a clock stepped backwards meanwhile).
func NewSample(t, serverMS, now int64) (s Sample, ok bool) {
	rtt := now - t
	if rtt < 0 {
		return Sample{}, false
	}
	return Sample{RTT: rtt, Offset: serverMS - (t + rtt/2)}, true
}

// Begin starts a round of samples.
func (c *Clock) Begin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inRound, c.have = true, false
}

// Add records a sample in the current round. Samples outside a round are
// ignored.
func (c *Clock) Add(s Sample) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.inRound {
		return
	}
	if !c.have || s.RTT < c.best.RTT {
		c.best, c.have = s, true
	}
}

// End finishes the round. If it had a sample, the lowest-RTT one becomes
// the offset, and End returns it with ok true.
func (c *Clock) End() (best Sample, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inRound = false
	if !c.have {
		return Sample{}, false
	}
	c.offset, c.synced = c.best.Offset, true
	return c.best, true
}

// Offset returns the current offset, and whether any round has set it. It
// is 0 (the local clock) until then.
func (c *Clock) Offset() (offsetMS int64, synced bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.offset, c.synced
}
