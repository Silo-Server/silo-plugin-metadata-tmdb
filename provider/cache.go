package provider

import (
	"context"
	"errors"
	"sync"
	"time"
)

type cacheEntry[V any] struct {
	val       V
	size      int
	fetchedAt time.Time
}

type waiterEntry struct {
	id          uint64
	hasDeadline bool
	deadline    time.Time
}

type inflightCall[V any] struct {
	done    chan struct{}
	val     V
	err     error
	nextID  uint64
	waiters []waiterEntry
	cancel  context.CancelFunc
	gen     uint64
}

func (call *inflightCall[V]) addWaiterLocked(ctx context.Context) uint64 {
	call.nextID++
	id := call.nextID
	dl, hasDL := ctx.Deadline()
	call.waiters = append(call.waiters, waiterEntry{
		id:          id,
		hasDeadline: hasDL,
		deadline:    dl,
	})
	return id
}

func (call *inflightCall[V]) removeWaiterLocked(id uint64) bool {
	for i, w := range call.waiters {
		if w.id == id {
			last := len(call.waiters) - 1
			call.waiters[i] = call.waiters[last]
			call.waiters = call.waiters[:last]
			break
		}
	}
	return len(call.waiters) == 0
}

// waitDeadlineError marks a rate-limiter wait rejection caused by the live
// waiters' deadline bound rather than a shared-fetch cancellation. A co-waiting
// caller whose own context allows waiting past deadline can retry.
type waitDeadlineError struct {
	deadline time.Time
	err      error
}

func (e *waitDeadlineError) Error() string { return e.err.Error() }
func (e *waitDeadlineError) Unwrap() error { return e.err }

// cacheFetchFunc performs a single upstream fetch for an inflight cache miss.
// waitDeadline returns the latest deadline among currently active waiters (or
// false when at least one active waiter has no deadline) so rate-limit waits
// never reserve slots past every live waiter's deadline.
type cacheFetchFunc[V any] func(fetchCtx context.Context, waitDeadline func() (time.Time, bool)) (V, int, error)

// responseCache is a bounded, TTL-expiring in-memory cache that coalesces
// concurrent fetches for the same key. Errors are never cached. If one waiter's
// context is canceled while another is still waiting, the shared fetch
// continues for the remaining waiters; once every waiter leaves, the shared
// fetch context is canceled. Clear bumps the cache generation so an inflight
// fetch started before an upstream switch cannot populate the cleared cache.
type responseCache[K comparable, V any] struct {
	gate          *sync.RWMutex // optional; RLock held across lookup/registration, ordered before mu
	mu            sync.Mutex
	ttl           time.Duration
	maxEntries    int
	maxBytes      int
	maxEntryBytes int
	totalBytes    int
	now           func() time.Time
	gen           uint64
	entries       map[K]cacheEntry[V]
	inflight      map[K]*inflightCall[V]
	cleanupTimer  *time.Timer
	cleanupSeq    uint64
}

func newResponseCache[K comparable, V any](ttl time.Duration, maxEntries, maxBytes, maxEntryBytes int, gate *sync.RWMutex) *responseCache[K, V] {
	return &responseCache[K, V]{
		gate:          gate,
		ttl:           ttl,
		maxEntries:    maxEntries,
		maxBytes:      maxBytes,
		maxEntryBytes: maxEntryBytes,
		now:           time.Now,
		entries:       make(map[K]cacheEntry[V]),
		inflight:      make(map[K]*inflightCall[V]),
	}
}

func (c *responseCache[K, V]) getOrFetch(
	ctx context.Context,
	key K,
	start func() cacheFetchFunc[V],
) (V, error) {
	for {
		if err := ctx.Err(); err != nil {
			var zero V
			return zero, err
		}

		if c.gate != nil {
			c.gate.RLock()
		}
		c.mu.Lock()
		if entry, ok := c.entries[key]; ok {
			if c.now().Sub(entry.fetchedAt) <= c.ttl {
				c.mu.Unlock()
				if c.gate != nil {
					c.gate.RUnlock()
				}
				return entry.val, nil
			}
			c.totalBytes -= entry.size
			delete(c.entries, key)
			if len(c.entries) == 0 {
				c.stopCleanupLocked()
			}
		}

		call, ok := c.inflight[key]
		var (
			waiterID uint64
			fetchCtx context.Context
			fetchFn  cacheFetchFunc[V]
		)
		if ok {
			waiterID = call.addWaiterLocked(ctx)
		} else {
			var fetchCancel context.CancelFunc
			fetchCtx, fetchCancel = context.WithCancel(context.WithoutCancel(ctx))
			call = &inflightCall[V]{
				done:   make(chan struct{}),
				cancel: fetchCancel,
				gen:    c.gen,
			}
			waiterID = call.addWaiterLocked(ctx)
			fetchFn = start()
			c.inflight[key] = call
		}
		c.mu.Unlock()
		if c.gate != nil {
			c.gate.RUnlock()
		}

		if !ok {
			go c.runFetch(key, call, fetchCtx, fetchFn)
		}

		select {
		case <-call.done:
			var wde *waitDeadlineError
			if errors.As(call.err, &wde) {
				if ctx.Err() == nil {
					if dl, hasDL := ctx.Deadline(); !hasDL || dl.After(wde.deadline) {
						continue
					}
				}
				var zero V
				return zero, wde.err
			}
			return call.val, call.err
		case <-ctx.Done():
			c.mu.Lock()
			shouldCancel := call.removeWaiterLocked(waiterID)
			if shouldCancel {
				if cur, exists := c.inflight[key]; exists && cur == call {
					delete(c.inflight, key)
				}
			}
			c.mu.Unlock()
			if shouldCancel {
				call.cancel()
			}
			var zero V
			return zero, ctx.Err()
		}
	}
}

func (c *responseCache[K, V]) runFetch(
	key K,
	call *inflightCall[V],
	fetchCtx context.Context,
	fetchFn cacheFetchFunc[V],
) {
	defer call.cancel()
	waitDeadline := func() (time.Time, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		var maxDL time.Time
		hasDL := false
		for _, w := range call.waiters {
			if !w.hasDeadline {
				return time.Time{}, false
			}
			if !hasDL || w.deadline.After(maxDL) {
				maxDL = w.deadline
				hasDL = true
			}
		}
		return maxDL, hasDL
	}
	val, size, err := fetchFn(fetchCtx, waitDeadline)
	c.mu.Lock()
	call.val = val
	call.err = err
	owned := false
	if cur, exists := c.inflight[key]; exists && cur == call {
		delete(c.inflight, key)
		owned = true
	}
	if owned && err == nil && c.gen == call.gen {
		c.storeLocked(key, val, size)
	}
	close(call.done)
	c.mu.Unlock()
}

func (c *responseCache[K, V]) storeLocked(key K, val V, size int) {
	if size < 0 {
		size = 0
	}
	now := c.now()
	if old, exists := c.entries[key]; exists {
		c.totalBytes -= old.size
		delete(c.entries, key)
	}
	if (c.maxEntryBytes > 0 && size > c.maxEntryBytes) || (c.maxBytes > 0 && size > c.maxBytes) {
		if len(c.entries) == 0 {
			c.stopCleanupLocked()
		}
		return
	}
	needsEviction := func() bool {
		if c.maxEntries > 0 && len(c.entries) >= c.maxEntries {
			return true
		}
		if c.maxBytes > 0 && c.totalBytes+size > c.maxBytes {
			return true
		}
		return false
	}
	if needsEviction() {
		for k, e := range c.entries {
			if now.Sub(e.fetchedAt) > c.ttl {
				c.totalBytes -= e.size
				delete(c.entries, k)
			}
		}
		for needsEviction() && len(c.entries) > 0 {
			var oldestKey K
			var oldestTime time.Time
			first := true
			for k, e := range c.entries {
				if first || e.fetchedAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = e.fetchedAt
					first = false
				}
			}
			if first {
				break
			}
			c.totalBytes -= c.entries[oldestKey].size
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = cacheEntry[V]{val: val, size: size, fetchedAt: now}
	c.totalBytes += size
	if c.ttl > 0 && c.cleanupTimer == nil {
		c.scheduleCleanupLocked(c.ttl + time.Millisecond)
	}
}

func (c *responseCache[K, V]) scheduleCleanupLocked(delay time.Duration) {
	if c.ttl <= 0 || len(c.entries) == 0 || c.cleanupTimer != nil {
		return
	}
	if delay <= 0 {
		delay = time.Millisecond
	}
	c.cleanupSeq++
	seq := c.cleanupSeq
	c.cleanupTimer = time.AfterFunc(delay, func() {
		c.pruneExpired(seq)
	})
}

func (c *responseCache[K, V]) stopCleanupLocked() {
	if c.cleanupTimer != nil {
		c.cleanupTimer.Stop()
		c.cleanupTimer = nil
		c.cleanupSeq++
	}
}

func (c *responseCache[K, V]) pruneExpired(seq uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if seq != c.cleanupSeq {
		return
	}
	c.cleanupTimer = nil
	now := c.now()
	var earliest time.Time
	first := true
	for k, e := range c.entries {
		if now.Sub(e.fetchedAt) > c.ttl {
			c.totalBytes -= e.size
			delete(c.entries, k)
			continue
		}
		if first || e.fetchedAt.Before(earliest) {
			earliest = e.fetchedAt
			first = false
		}
	}
	if !first {
		delay := earliest.Add(c.ttl).Sub(now) + time.Millisecond
		if delay <= 0 {
			delay = time.Millisecond
		}
		c.scheduleCleanupLocked(delay)
	}
}

func (c *responseCache[K, V]) clear() {
	c.mu.Lock()
	c.gen++
	c.totalBytes = 0
	clear(c.entries)
	clear(c.inflight)
	c.stopCleanupLocked()
	c.mu.Unlock()
}
