package main

import (
	"context"
	"sync/atomic"
	"time"
)

type mediaOperation struct {
	id             string
	mode           string
	format         string
	quality        string
	started        time.Time
	entry          string
	tracks         int
	durationGroup  string
	readyAt        time.Time
	selectedAt     time.Time
	choice         time.Duration
	first          atomic.Bool
	searchAttempts atomic.Int64
	searchProfile  atomic.Pointer[youtubeProfile]
	stream         atomic.Pointer[streamProperties]
	albumDeno      atomic.Pointer[denoStats]
}

// Keep non-timing details out of SQLite measurements and Prometheus labels.
// A completed selection owns its stream; only the initial search is shared.
type lastMediaTrace struct {
	id             string
	searchAttempts int64
	searchProfile  *youtubeProfile
	stream         *streamProperties
	albumDeno      *denoStats
}

type mediaOperationKey struct{}

func newMediaOperation(mode string) *mediaOperation {
	id, _ := randomID()
	return &mediaOperation{id: id, mode: mode, started: time.Now()}
}

// Local receipt through dispatch includes storage, queue capacity, and
// earlier updates for the same owner. Old persisted rows lack this clock.
type updateTiming struct{ received, handling time.Time }

func (a *app) currentTiming(userID int64) updateTiming {
	if r := a.receiptFor(userID); r != nil {
		return r.timing
	}
	return updateTiming{}
}

func (t updateTiming) begin(mode, entry string) *mediaOperation {
	op := newMediaOperation(mode)
	op.entry = entry
	if !t.received.IsZero() && !t.received.After(t.handling) {
		op.started = t.received
		t.recordDispatch(op)
	}
	return op
}

func (t updateTiming) recordDispatch(op *mediaOperation) {
	if !t.received.IsZero() && !t.received.After(t.handling) {
		logMediaElapsed(withMediaOperation(context.Background(), op), "dispatch_queue", "telegram", t.handling.Sub(t.received), 0, true)
	}
}

// Each choice gets its own delivery state, even if a keyboard contains
// several candidates or is used a second time.
func (op *mediaOperation) branch() *mediaOperation {
	next := &mediaOperation{id: op.id, mode: op.mode, entry: op.entry, started: op.started, choice: op.choice, readyAt: op.readyAt, selectedAt: op.selectedAt}
	next.searchAttempts.Store(op.searchAttempts.Load())
	next.searchProfile.Store(op.searchProfile.Load())
	return next
}

func (op *mediaOperation) selected(t updateTiming) *mediaOperation {
	next := op.branch()
	if !op.readyAt.IsZero() {
		at := t.received
		if at.IsZero() {
			at = time.Now()
		}
		next.selectedAt = at
		next.choice += max(0, at.Sub(op.readyAt))
		next.readyAt = time.Time{}
		t.recordDispatch(next)
	}
	return next
}

// Start waiting only after Telegram accepts the keyboard. Callback work
// (including a second prompt for format) stays in bot processing time.
func (a *app) waitForChoice(keys ...string) {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, key := range keys {
		p, ok := a.urls[key]
		if !ok || p.operation == nil {
			continue
		}
		p.operation = p.operation.branch()
		p.operation.readyAt = now
		a.urls[key] = p
	}
}

func (a *app) selectURL(key string, userID, chatID int64) (pendingURL, bool) {
	p, ok := a.getURL(key, userID, chatID)
	if !ok || p.operation == nil || p.operation.readyAt.IsZero() {
		return p, ok
	}
	op := p.operation.selected(a.currentTiming(userID))
	a.mu.Lock()
	defer a.mu.Unlock()
	current, ok := a.urls[key]
	if !ok || current.operation != p.operation {
		return pendingURL{}, false
	}
	current.operation = op
	a.urls[key] = current
	return current, true
}

func (op *mediaOperation) configure(p pendingURL, format, quality string) {
	op.format, op.quality = format, quality
	op.tracks = selectedTrackCount(p)
	seconds := p.Preview.DurationSeconds
	switch {
	case op.tracks != 1 || p.Preview.IsPlaylist || len(p.Batch) > 0:
		op.durationGroup = "collection"
	case seconds <= 0:
		op.durationGroup = "unknown"
	case seconds < 120:
		op.durationGroup = "lt2m"
	case seconds <= 360:
		op.durationGroup = "2to6m"
	default:
		op.durationGroup = "gt6m"
	}
}

// An immutable snapshot belongs to this selection, not the search keyboard.
// Track preparations can overlap: do not present their sum as wall time.
func (op *mediaOperation) observeAlbumDeno(d denoStats) {
	if op == nil || op.tracks < 2 || d.calls == 0 {
		return
	}
	for {
		prev := op.albumDeno.Load()
		next := d
		if prev != nil {
			next.calls += prev.calls
			next.longest = max(next.longest, prev.longest)
		}
		if op.albumDeno.CompareAndSwap(prev, &next) {
			return
		}
	}
}

func (a *app) finishMedia(ctx context.Context, userID int64, source string, ok bool) {
	op := mediaOperationFromContext(ctx)
	elapsed := time.Since(op.started)
	if op.choice > 0 {
		logMediaElapsed(ctx, "choice_wait", "telegram", op.choice, 0, true)
	}
	logMediaElapsed(ctx, "request_total", source, elapsed, 0, ok)
	logMediaElapsed(ctx, "request_processing", source, max(0, elapsed-op.choice), 0, ok)
	// Only the in-memory pointer for /perf last links the random ID to the requester.
	a.mu.Lock()
	a.lastTrace.set(userID, lastMediaTrace{
		id: op.id, searchAttempts: op.searchAttempts.Load(), searchProfile: op.searchProfile.Load(),
		stream: op.stream.Load(), albumDeno: op.albumDeno.Load(),
	})
	a.mu.Unlock()
}

func withMediaOperation(ctx context.Context, operation *mediaOperation) context.Context {
	if operation == nil {
		return ctx
	}
	return context.WithValue(ctx, mediaOperationKey{}, operation)
}

func mediaOperationFromContext(ctx context.Context) *mediaOperation {
	operation, _ := ctx.Value(mediaOperationKey{}).(*mediaOperation)
	return operation
}

func (operation *mediaOperation) delivered(ctx context.Context) {
	if operation == nil {
		return
	}
	if operation.first.CompareAndSwap(false, true) {
		elapsed := time.Since(operation.started)
		if !operation.selectedAt.IsZero() {
			logMediaElapsed(ctx, "selection_to_delivery", "telegram", max(0, operation.started.Add(elapsed).Sub(operation.selectedAt)), 0, true)
		}
		logMediaElapsed(ctx, "request_first_delivery", "telegram", elapsed, 0, true)
		logMediaElapsed(ctx, "first_delivery_processing", "telegram", max(0, elapsed-operation.choice), 0, true)
	}
}

func reporterContext(reporter *statusReporter) context.Context {
	if reporter != nil && reporter.ctx != nil {
		return reporter.ctx
	}
	return context.Background()
}
