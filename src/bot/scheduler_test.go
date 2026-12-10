package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"musicbot/src/internal/queue"
)

func TestDefaultDownloadGateRunsSevenWithoutWaitingQueue(t *testing.T) {
	gate := queue.NewGate(maxParallelDownloads, 0)
	releases := make([]func(), 0, maxParallelDownloads)
	for i := 0; i < maxParallelDownloads; i++ {
		_, release, err := gate.Acquire(context.Background())
		if err != nil {
			t.Fatalf("acquire %d: %v", i+1, err)
		}
		releases = append(releases, release)
	}
	if _, _, err := gate.Acquire(context.Background()); !errors.Is(err, queue.ErrFull) {
		t.Fatalf("eighth acquire err=%v, want queue.ErrFull", err)
	}
	for _, release := range releases {
		release()
	}
}

func TestFlightGroupDeduplicatesWork(t *testing.T) {
	var group flightGroup
	var calls atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			entry, err := group.doContext(context.Background(), "same", func(context.Context) (cachedAudio, error) {
				calls.Add(1)
				time.Sleep(20 * time.Millisecond)
				return cachedAudio{FileID: "one"}, nil
			})
			if err != nil || entry.FileID != "one" {
				t.Errorf("entry=%#v err=%v", entry, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("work called %d times", got)
	}
}
