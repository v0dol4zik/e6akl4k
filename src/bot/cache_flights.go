package main

import (
	"context"
	"sync"
)

type flightCall struct {
	done   chan struct{}
	value  cachedAudio
	err    error
	refs   int
	cancel context.CancelFunc
}

type flightGroup struct {
	mu sync.Mutex
	m  map[string]*flightCall
}

func (g *flightGroup) do(ctx context.Context, key string, fn func() (cachedAudio, error)) (cachedAudio, error) {
	return g.doContext(ctx, key, func(context.Context) (cachedAudio, error) { return fn() })
}

func (g *flightGroup) doContext(ctx context.Context, key string, fn func(context.Context) (cachedAudio, error)) (cachedAudio, error) {
	if err := ctx.Err(); err != nil {
		return cachedAudio{}, err
	}
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*flightCall)
	}
	call := g.m[key]
	if call == nil {
		workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &flightCall{done: make(chan struct{}), cancel: cancel}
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
		return cachedAudio{}, ctx.Err()
	}
}
