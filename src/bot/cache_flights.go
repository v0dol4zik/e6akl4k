package main

import (
	"context"
	"sync"
)

type flightCall[T any] struct {
	done   chan struct{}
	value  T
	err    error
	refs   int
	cancel context.CancelFunc
}

// sharedFlights keeps a job alive while any recipient still needs its result.
// The result is shared; callers must not mutate it.
type sharedFlights[T any] struct {
	mu sync.Mutex
	m  map[string]*flightCall[T]
}

type flightGroup = sharedFlights[cachedAudio]

func (g *sharedFlights[T]) doContext(ctx context.Context, key string, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*flightCall[T])
	}
	call := g.m[key]
	if call == nil {
		workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &flightCall[T]{done: make(chan struct{}), cancel: cancel}
		g.m[key] = call
		go func() {
			call.value, call.err = fn(workCtx)
			cancel()
			g.mu.Lock()
			if g.m[key] == call {
				delete(g.m, key)
			}
			close(call.done)
			g.mu.Unlock()
		}()
	}
	call.refs++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		call.refs--
		last := call.refs == 0
		if last {
			if g.m[key] == call {
				delete(g.m, key)
			}
			call.cancel()
		}
		g.mu.Unlock()
		if last {
			<-call.done
		}
	}()
	select {
	case <-call.done:
		return call.value, call.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}
