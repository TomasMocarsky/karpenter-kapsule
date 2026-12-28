package kapsule

import (
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

const (
	failuresAllowed  = 3
	mostDoublings    = 10
	longestPause     = 15 * time.Minute
	longestJoinPause = 2 * time.Hour
	forgetFailure    = time.Hour
)

type brakes struct {
	clock clock.PassiveClock
	mu    sync.Mutex
	keys  map[string]*brake
	seen  map[types.UID]time.Time
}

type brake struct {
	failures int
	rounds   int
	failing  bool
	raised   time.Time
	last     time.Time
	until    time.Time
	because  string
}

func newBrakes(clk clock.PassiveClock) *brakes {
	return &brakes{clock: clk, keys: map[string]*brake{}, seen: map[types.UID]time.Time{}}
}

func classOf(nc *karpv1.NodeClaim) string {
	if nc.Spec.NodeClassRef == nil {
		return ""
	}
	return nc.Spec.NodeClassRef.Name
}

func offeringOf(class, name, zone string) string {
	return class + "|" + name + "|" + zone
}

func (b *brakes) of(key string) *brake {
	if b.keys[key] == nil {
		b.keys[key] = &brake{}
	}
	return b.keys[key]
}

func (b *brakes) fail(nc *karpv1.NodeClaim, because string, longest time.Duration, also ...string) (first bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock.Now()
	for uid, at := range b.seen {
		if now.Sub(at) > forgetFailure {
			delete(b.seen, uid)
		}
	}
	_, known := b.seen[nc.UID]
	b.seen[nc.UID] = now
	if known {
		return false
	}
	for _, key := range append([]string{classOf(nc)}, also...) {
		b.of(key).count(nc.CreationTimestamp.Time, now, because, longest)
	}
	return true
}

func (c *brake) count(ordered, now time.Time, because string, longest time.Duration) {
	c.failures++
	c.last = now
	sameRound := c.rounds > 0 && ordered.Before(c.raised)
	if c.failures < failuresAllowed || sameRound {
		return
	}
	if c.pause(now, min(time.Minute<<min(c.rounds, mostDoublings), longest), because) {
		c.failing = true
	}
	c.rounds++
	c.raised = now
}

func (b *brakes) hold(key string, d time.Duration, because string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.of(key)
	if c.pause(b.clock.Now(), d, because) {
		c.failing = false
	}
}

func (c *brake) pause(now time.Time, d time.Duration, because string) (longer bool) {
	until := now.Add(d)
	if !until.After(c.until) {
		return false
	}
	c.until, c.because = until, because
	return true
}

func (b *brakes) works(since time.Time, keys ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, key := range keys {
		c := b.of(key)
		if !since.After(c.last) {
			continue
		}
		c.failures, c.rounds = 0, 0
		if c.failing {
			c.failing, c.until = false, time.Time{}
		}
	}
}

func (b *brakes) on(key string) (because string, paused bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.of(key)
	return c.because, b.clock.Now().Before(c.until)
}

func (b *brakes) doubtful(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.of(key)
	return c.failures > 0 && b.clock.Since(c.last) < longestJoinPause
}
