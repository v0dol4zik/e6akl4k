package queue

import (
	"context"
	"errors"
	"testing"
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
