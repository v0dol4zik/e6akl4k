package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
)

func queueRejections(t *testing.T, h *batchHarness) int64 {
	t.Helper()
	stats, err := h.state.stats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return stats.QueueRejected
}

func TestPlaylistZIPQueueRejected(t *testing.T) {
	for _, tc := range []struct {
		name    string
		workers int
		legacy  bool
	}{
		{"one worker", 1, false},
		{"two workers", 2, false},
		{"without snapshot", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, key, _ := newZIPReviewHarness(t, tc.workers)
			a := h.app
			if tc.legacy {
				p, ok := a.popURL(key, 10, 10)
				if !ok {
					t.Fatal("missing choice")
				}
				p.Preview.PlaylistSnapshot = nil
				a.restoreURL(key, p)
			}
			a.downloads = queue.NewGate(1, 0)
			_, release, err := a.downloads.Acquire(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			h.snapshot()
			before := queueRejections(t, h)
			a.handleCallback(batchCallback("delivery:zip:mp3:320:" + key))
			after := queueRejections(t, h)
			calls := h.snapshot()
			retry := "dl:mp3:320:" + key
			var busy string
			for _, c := range calls {
				if c.text == locale.Text("queue_full", "en") && strings.Contains(c.markup, retry) {
					busy = c.text
				}
			}
			t.Logf("queue_rejected delta=%d, retry message=%q", after-before, busy)
			if after-before != 1 {
				t.Errorf("queue_rejected delta=%d, want 1", after-before)
			}
			if busy == "" || h.count("sendAudio", calls)+h.count("sendDocument", calls) != 0 {
				t.Fatalf("unexpected queue feedback: %+v", calls)
			}

			release()
			a.handleCallback(batchCallback(retry))
			delta := queueRejections(t, h) - after
			documents := h.count("sendDocument", h.snapshot())
			t.Logf("retry queue_rejected delta=%d, documents=%d", delta, documents)
			if documents != 1 || delta != 0 {
				t.Fatal("retry must send one ZIP without a rejection")
			}
		})
	}
}

func TestPlaylistZIPQueuedCancellation(t *testing.T) {
	h, key, _ := newZIPReviewHarness(t, 2)
	a := h.app
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	a.ctx = ctx
	a.downloads = queue.NewGate(1, 1)
	_, release, err := a.downloads.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	before := queueRejections(t, h)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.handleCallback(batchCallback("delivery:zip:mp3:320:" + key))
	}()
	defer func() { stop(); <-done }()
	waitReviewStage(t, ctx, "waiting for ZIP slot", func() bool {
		_, waiting, _ := a.downloads.Snapshot()
		return waiting == 1
	})
	a.handleCallback(activeCancelButton(t, h))
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("queued cancellation timed out")
	}
	delta := queueRejections(t, h) - before
	t.Logf("cancel queue_rejected delta=%d", delta)
	calls := checkDownloadOutcome(t, h, "cancelled", 0)
	if delta != 0 || h.count("sendAudio", calls)+h.count("sendDocument", calls) != 0 {
		t.Fatal("cancellation must not reject or deliver media")
	}
}
