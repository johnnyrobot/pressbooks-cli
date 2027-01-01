// Package cli's single answer to "how hard may this tool hit one backend
// across a fan-out of many hosts." Commands that fan out across bundled
// networks (sweepNetworks in search.go, probeHosts in networks.go) route
// through backendKey and backendLimiter here, rather than picking their own
// concurrency number.
package cli

import (
	"context"
	"strings"
	"sync"
	"time"
)

// backendKey groups hosts that share one physical serving backend, so
// per-backend concurrency and pacing (backendLimiter) can be enforced
// independently of DNS naming. Every *.pressbooks.pub host is one shared,
// centrally operated Pressbooks Network Manager instance and answers as a
// single origin to rate limiting — do not simplify this back to grouping by
// hostname.
func backendKey(host string) string {
	if host == "pressbooks.pub" || strings.HasSuffix(host, ".pressbooks.pub") {
		return "pressbooks.pub"
	}
	return host
}

// backendPace is the minimum gap enforced between one crawl or probe for a
// shared backend finishing and the next one for that same backend starting.
// Serializing crawls per backend (backendLimiter) is not enough on its own.
// A var, not a const, so a test exercising a sweep or a doctor run with a
// fake client is not paying wall-clock for a delay that only matters against
// a real server.
var backendPace = 300 * time.Millisecond

// backendLimiter enforces two per-backend courtesies across a fan-out: at
// most one request in flight per backend, and the minimum pace (backendPace)
// between one turn finishing and the next starting. A host that is its own
// backend key (every bundled network outside *.pressbooks.pub) is unaffected
// by either and still proceeds in parallel with everything else.
type backendLimiter struct {
	mu    sync.Mutex
	slots map[string]chan struct{}
	last  map[string]time.Time
}

func newBackendLimiter() *backendLimiter {
	return &backendLimiter{slots: map[string]chan struct{}{}, last: map[string]time.Time{}}
}

// acquire blocks until it is this host's backend's turn, then reserves that
// turn; the caller must call release exactly once afterward, whether its
// request succeeded or failed.
func (b *backendLimiter) acquire(ctx context.Context, host string) error {
	key := backendKey(host)
	b.mu.Lock()
	slot, ok := b.slots[key]
	if !ok {
		slot = make(chan struct{}, 1)
		b.slots[key] = slot
	}
	b.mu.Unlock()

	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}

	b.mu.Lock()
	wait := backendPace - time.Since(b.last[key])
	b.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	select {
	case <-time.After(wait):
		return nil
	case <-ctx.Done():
		<-slot
		return ctx.Err()
	}
}

func (b *backendLimiter) release(host string) {
	key := backendKey(host)
	b.mu.Lock()
	b.last[key] = time.Now()
	slot := b.slots[key]
	b.mu.Unlock()
	<-slot
}
