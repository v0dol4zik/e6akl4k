package queue

import (
	"context"
	"errors"
	"sync"
	"time"
)

var ErrFull = errors.New("очередь заполнена")

type Gate struct {
	mu          sync.Mutex
	workerLimit int
	queueLimit  int
	active      int
	waiters     []*gateWaiter
}

type gateWaiter struct {
	ready        chan struct{}
	granted      bool
	continuation bool
}

func NewGate(workers, queue int) *Gate {
	if workers < 1 {
		workers = 1
	}
	if queue < 0 {
		queue = 0
	}
	return &Gate{workerLimit: workers, queueLimit: queue}
}

// TryAcquire admits optional work only when it can run immediately without
// overtaking any queued job. Like Acquire, the returned release is idempotent.
func (g *Gate) TryAcquire() (release func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active >= g.workerLimit || len(g.waiters) != 0 {
		return nil, false
	}
	g.active++
	return g.releaseFunc(), true
}

func (g *Gate) Acquire(ctx context.Context) (int, func(), error) {
	return g.AcquireNotify(ctx, nil)
}

func (g *Gate) AcquireNotify(ctx context.Context, queued func(int)) (int, func(), error) {
	return g.acquireJob(ctx, queued, false)
}

// Continuations belong to an admitted request, which may yield its slot
// between tracks even with no queue for new requests. At most three workers per
// request and 256 update handlers bound this separate queue to 768 waiters.
func (g *Gate) AcquireContinuation(ctx context.Context, queued func(int)) (int, func(), error) {
	return g.acquireJob(ctx, queued, true)
}

func (g *Gate) acquireJob(ctx context.Context, queued func(int), continuation bool) (int, func(), error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	g.mu.Lock()
	if g.active < g.workerLimit && len(g.waiters) == 0 {
		g.active++
		g.mu.Unlock()
		return 0, g.releaseFunc(), nil
	}
	waiting := 0
	for _, waiter := range g.waiters {
		if waiter.continuation == continuation {
			waiting++
		}
	}
	limit := g.queueLimit
	if continuation {
		limit = 768
	}
	if waiting >= limit {
		g.mu.Unlock()
		return 0, nil, ErrFull
	}
	waiter := &gateWaiter{ready: make(chan struct{}), continuation: continuation}
	g.waiters = append(g.waiters, waiter)
	position := len(g.waiters)
	g.mu.Unlock()
	if queued != nil {
		queued(position)
	}
	select {
	case <-waiter.ready:
		return position, g.releaseFunc(), nil
	case <-ctx.Done():
		g.mu.Lock()
		if waiter.granted {
			g.active--
			g.grantNextLocked()
		} else {
			for i, queuedWaiter := range g.waiters {
				if queuedWaiter == waiter {
					g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
					break
				}
			}
		}
		g.mu.Unlock()
		return position, nil, ctx.Err()
	}
}

func (g *Gate) releaseFunc() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			if g.active > 0 {
				g.active--
			}
			g.grantNextLocked()
			g.mu.Unlock()
		})
	}
}

func (g *Gate) grantNextLocked() {
	if g.active >= g.workerLimit || len(g.waiters) == 0 {
		return
	}
	waiter := g.waiters[0]
	g.waiters = g.waiters[1:]
	g.active++
	waiter.granted = true
	close(waiter.ready)
}

func (g *Gate) Snapshot() (active, waiting, capacity int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active, len(g.waiters), g.workerLimit
}

type rateBucket struct {
	started time.Time
	count   int
}

type RateLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	nextSweep time.Time
	buckets   map[int64]rateBucket
}

func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	return &RateLimiter{limit: limit, window: window, buckets: make(map[int64]rateBucket)}
}

func (r *RateLimiter) Allow(userID int64) (bool, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	// Limit global reclamation to one pass per window. Each caller still
	// checks its own bucket below, even when the pass is deferred.
	if len(r.buckets) > 10_000 && !now.Before(r.nextSweep) {
		r.nextSweep = now.Add(r.window)
		for id, old := range r.buckets {
			if now.Sub(old.started) >= r.window {
				delete(r.buckets, id)
			}
		}
	}
	bucket := r.buckets[userID]
	if bucket.started.IsZero() || now.Sub(bucket.started) >= r.window {
		r.buckets[userID] = rateBucket{started: now, count: 1}
		return true, 0
	}
	if bucket.count >= r.limit {
		return false, r.window - now.Sub(bucket.started)
	}
	bucket.count++
	r.buckets[userID] = bucket
	return true, 0
}
