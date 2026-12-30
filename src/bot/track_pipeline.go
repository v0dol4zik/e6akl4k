package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"musicbot/src/internal/queue"
)

// orderedTracks keeps at most width tracks in preparation or awaiting delivery.
// A slow upload applies backpressure before another source process is started.
// consume owns each result until it returns; cleanup also runs on cancellation.
func (a *app) orderedTracks(ctx context.Context, count, width int, prepare func(context.Context, int) preparedTrack, consume func(int, preparedTrack) error) error {
	return a.windowedTracks(ctx, count, width, width, prepare, consume)
}

// window bounds prepared files and queued work independently of the worker
// count. A slow position need not idle other workers at an album boundary.
func (a *app) windowedTracks(ctx context.Context, count, width, window int, prepare func(context.Context, int) preparedTrack, consume func(int, preparedTrack) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if count == 0 {
		return nil
	}
	width = min(max(width, 1), count)
	window = min(max(width, window), count)
	jobs := make(chan int, window)
	ready := make([]chan preparedTrack, count)
	for i := range ready {
		ready[i] = make(chan preparedTrack, 1)
	}
	for i := range window {
		jobs <- i
	}
	// A worker may have dequeued an earlier position but not started it
	// yet. Keep those positions deliverable even after a later rejection.
	var stopAt atomic.Int64
	stopAt.Store(int64(count))
	var workers sync.WaitGroup
	for range width {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case i, ok := <-jobs:
					if !ok || ctx.Err() != nil || int64(i) >= stopAt.Load() {
						return
					}
					track := prepare(ctx, i)
					if errors.Is(track.err, queue.ErrFull) {
						stopAt.CompareAndSwap(int64(count), int64(i))
					}
					ready[i] <- track
				}
			}
		})
	}
	cleanup := func(track preparedTrack) {
		a.downloader.clearSessions(track.results)
		if track.release != nil {
			track.release()
		}
	}
	defer func() {
		cancel()
		close(jobs)
		workers.Wait()
		for _, ch := range ready {
			select {
			case track := <-ch:
				cleanup(track)
			default:
			}
		}
	}()
	for i := range count {
		var track preparedTrack
		select {
		case <-ctx.Done():
			return ctx.Err()
		case track = <-ready[i]:
		}
		err := consume(i, track)
		cleanup(track)
		if err != nil {
			return err
		}
		if next := i + window; next < count {
			jobs <- next
		}
	}
	return nil
}

// A request enters the normal queue once. Subsequent tracks yield their slots
// and join the bounded continuation queue, even when the new-job queue is zero.
type trackAdmission struct {
	once    sync.Once
	mu      sync.Mutex
	initial func()
	err     error
}

func (b *trackAdmission) acquire(ctx context.Context, a *app, queued func(int), rawURL, format, quality string) (func(), error) {
	started := time.Now()
	b.once.Do(func() {
		_, b.initial, b.err = a.downloads.AcquireNotify(ctx, queued)
		if errors.Is(b.err, queue.ErrFull) && a.store != nil {
			a.store.increment(a.ctx, "queue_rejected")
		}
	})
	b.mu.Lock()
	slot, err := b.initial, b.err
	b.initial = nil
	b.mu.Unlock()
	if err == nil && slot == nil {
		_, slot, err = a.downloads.AcquireContinuation(ctx, queued)
	}
	logMediaStageContext(ctx, "download_queue", sourceHost(rawURL), started, 0, err == nil, "format", format, "quality", quality)
	return slot, err
}

func (a *app) streamBatch(ctx context.Context, chatID int64, items []pendingURL, format, quality, lang string, reporter *statusReporter) (deliveryReport, error) {
	// Only inspect the immutable pre-restart snapshot in preparation workers;
	// the ordered consumer records new confirmations concurrently.
	skip := make([]bool, len(items))
	for i := range items {
		skip[i] = receiptFrom(ctx).sent(i + 1)
	}
	var admission trackAdmission
	var diskErr error
	report := deliveryReport{}
	err := a.orderedTracks(ctx, len(items), min(a.cfg.BatchDownloadWorkers, a.cfg.DownloadWorkers), func(ctx context.Context, i int) preparedTrack {
		if skip[i] {
			return preparedTrack{}
		}
		item := items[i]
		if cached, ok := a.cachedResult(ctx, item, format, quality); ok {
			return preparedTrack{results: []downloadResult{cached}}
		}
		return a.prepareBatchSource(ctx, item, format, quality, &admission, nil)
	}, func(i int, track preparedTrack) error {
		if skip[i] {
			report.Delivered++
			return nil
		}
		if track.err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(track.err, queue.ErrFull) {
				return track.err
			}
			if errors.Is(track.err, errDiskFull) {
				diskErr = track.err
				report.Failed++
				return nil // Can still send the remaining ready/cache-only tracks.
			}
			// A failed source must not discard later prepared tracks or suppress
			// the partial-delivery summary. Request cancellation/admission stay fatal.
			item := items[i]
			track.results = []downloadResult{{URL: item.URL, Title: item.Preview.Title, Artist: item.Preview.Artist, Quality: quality, Error: track.err.Error()}}
		}
		// Delivery makes its own cleanup call; the outer one is idempotent.
		for j := range track.results {
			track.results[j].Position, track.results[j].Total = i+1, len(items)
			if track.results[j].URL == "" {
				track.results[j].URL = items[i].URL
			}
			if track.results[j].Error != "" && !track.results[j].TooLarge {
				a.checkDownloadCookieFailure(track.results[j].Error, sourceHost(track.results[j].URL))
			}
		}
		sent, err := a.sendResultsIndividuallyWithSummary(chatID, track.results, format, lang, false, reporter)
		report.add(sent)
		if report.Interrupted {
			return ctx.Err()
		}
		if errors.Is(err, errDiskFull) {
			diskErr = err // Only the stale file ID needed a new write.
			return nil
		}
		return err
	})
	return report, firstError(err, diskErr)
}
