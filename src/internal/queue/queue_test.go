package queue

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestJobGateBoundsWorkersAndQueue(t *testing.T) {
	gate := NewGate(1, 1)
	_, releaseFirst, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	secondReady := make(chan func(), 1)
	queued := make(chan int, 1)
	go func() {
		_, release, acquireErr := gate.AcquireNotify(context.Background(), func(position int) { queued <- position })
		if acquireErr == nil {
			secondReady <- release
		}
	}()
	select {
	case position := <-queued:
		if position != 1 {
			t.Fatalf("position=%d", position)
		}
	case <-time.After(time.Second):
		t.Fatal("job did not enter queue")
	}
	if _, _, err := gate.Acquire(context.Background()); !errors.Is(err, ErrFull) {
		t.Fatalf("third Acquire err=%v", err)
	}
	releaseFirst()
	select {
	case release := <-secondReady:
		release()
	case <-time.After(time.Second):
		t.Fatal("queued job did not start")
	}
}

func TestJobGateIsFIFO(t *testing.T) {
	gate := NewGate(1, 3)
	_, release, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan int, 2)
	queued := make(chan int, 2)
	for id := 1; id <= 2; id++ {
		id := id
		go func() {
			_, done, err := gate.AcquireNotify(context.Background(), func(position int) { queued <- position })
			if err == nil {
				started <- id
				done()
			}
		}()
		if position := <-queued; position != id {
			t.Fatalf("job %d position=%d", id, position)
		}
	}
	release()
	if first, second := <-started, <-started; first != 1 || second != 2 {
		t.Fatalf("start order=%d,%d", first, second)
	}
}

func TestJobGateCancellationAdvancesFIFOQueue(t *testing.T) {
	gate := NewGate(1, 2)
	_, release, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	firstQueued := make(chan struct{})
	go func() {
		_, _, err := gate.AcquireNotify(ctx, func(int) { close(firstQueued) })
		firstDone <- err
	}()
	<-firstQueued
	secondStarted := make(chan struct{})
	go func() {
		_, done, err := gate.Acquire(context.Background())
		if err == nil {
			close(secondStarted)
			done()
		}
	}()
	cancel()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter err=%v", err)
	}
	release()
	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("next waiter did not start")
	}
}

func TestRateLimiterWindow(t *testing.T) {
	limiter := NewRateLimiter(2, 20*time.Millisecond)
	if ok, _ := limiter.Allow(1); !ok {
		t.Fatal("first request rejected")
	}
	if ok, _ := limiter.Allow(1); !ok {
		t.Fatal("second request rejected")
	}
	if ok, retry := limiter.Allow(1); ok || retry <= 0 {
		t.Fatalf("third request ok=%v retry=%v", ok, retry)
	}
	time.Sleep(25 * time.Millisecond)
	if ok, _ := limiter.Allow(1); !ok {
		t.Fatal("request after window rejected")
	}
}

func TestLargeLimiterSweepsOncePerWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRateLimiter(1, time.Minute)
		for i := range 10002 {
			r.Allow(int64(i))
		}
		deadline := r.nextSweep
		time.Sleep(time.Second)
		if ok, _ := r.Allow(1); ok || r.nextSweep != deadline || deadline.IsZero() {
			t.Fatal("repeated scan or limit bypass")
		}
		const recent = 20000
		r.Allow(recent)
		time.Sleep(59 * time.Second)
		if ok, _ := r.Allow(1); !ok || len(r.buckets) != 2 {
			t.Fatal("expired window not reclaimed")
		}
		if ok, retry := r.Allow(recent); ok || retry != time.Second {
			t.Fatalf("sweep changed active limit: ok=%v retry=%v", ok, retry)
		}
		time.Sleep(time.Second)
		if ok, _ := r.Allow(recent); !ok {
			t.Fatal("individual expiry must not wait for global sweep")
		}
	})
}

func BenchmarkRateLimiterLargeWindow(b *testing.B) {
	r := NewRateLimiter(12, time.Minute)
	for i := range 20000 {
		r.Allow(int64(i))
	}
	for b.Loop() {
		r.Allow(1)
	}
}

func TestOptionalSlotNeverQueues(t *testing.T) {
	g := NewGate(1, 1)
	first, ok := g.TryAcquire()
	if !ok {
		t.Fatal("free slot unavailable")
	}
	if _, ok := g.TryAcquire(); ok {
		t.Fatal("oversubscribed")
	}
	if n, w, _ := g.Snapshot(); n != 1 || w != 0 {
		t.Fatalf("active=%d waiting=%d", n, w)
	}
	first()
	first()
	if n, _, _ := g.Snapshot(); n != 0 {
		t.Fatal("leaked slot")
	}
}
