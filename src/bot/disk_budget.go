package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	diskWaitTimeout = 15 * time.Minute
	// shortcut: samples cannot prevent transient overshoot; use a filesystem quota if a hard limit is needed.
	diskSampleInterval = 500 * time.Millisecond
	diskBatchFactor    = 2 // Source and converted audio or archive can coexist.
)

var errDiskFull = errors.New("not enough free disk space")

type diskBudget struct {
	mu                sync.Mutex
	leases            map[*diskLease]struct{}
	active            int
	monitoring        bool
	floor             int64
	lastFree, pending int64 // latest sample under mu
	free              func() (int64, error)
	poll              time.Duration
	timeout           time.Duration

	groups chan struct{} // One slot per monitored command, retained through quarantine.
	probe  func(int) (bool, error)
	leader leaderOps
}

// A lease holds an unassigned allowance or one writer's grant. After it
// closes, Statfs accounts for remaining blocks. Only quarantine retains
// the entire write promise beyond close, even if all paths were unlinked.
type diskLease struct {
	budget     *diskBudget
	limit      int64
	dirs       map[string]struct{}
	writer     *diskWriter
	closed     bool
	quarantine *groupQuarantine
}

type diskWriter struct {
	trace  string
	cancel context.CancelCauseFunc
	idle   bool
	failed bool
	used   int64 // pressure only, never allocation credit
}

type diskScopeKey struct{}
type diskScope struct {
	budget *diskBudget
	lease  *diskLease
	dir    string
}

func diskScopeFrom(ctx context.Context) diskScope {
	scope, _ := ctx.Value(diskScopeKey{}).(diskScope)
	return scope
}

func withDiskBudget(ctx context.Context, b *diskBudget) context.Context {
	if diskScopeFrom(ctx).budget == b {
		return ctx
	}
	return context.WithValue(ctx, diskScopeKey{}, diskScope{budget: b})
}

func (l *diskLease) bind(ctx context.Context) context.Context {
	if l == nil {
		return ctx
	}
	return context.WithValue(ctx, diskScopeKey{}, diskScope{budget: l.budget, lease: l})
}

func newDiskBudget(free func() (int64, error), floor int64) *diskBudget {
	return &diskBudget{
		leases: make(map[*diskLease]struct{}), free: free, floor: floor, poll: 5 * time.Second, timeout: diskWaitTimeout,
		groups: make(chan struct{}, 64), probe: liveGroupMember, leader: defaultLeader,
	}
}

func diskFree(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(filepath.Clean(path), &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail * uint64(stat.Bsize)), nil
}

func (b *diskBudget) acquire(ctx context.Context, bytes int64, waiting func()) (*diskLease, error) {
	return b.reserve(ctx, bytes, true, waiting)
}

func (b *diskBudget) reserve(ctx context.Context, bytes int64, wait bool, waiting func()) (*diskLease, error) {
	if b == nil || bytes <= 0 {
		return nil, nil
	}
	deadline := time.Now().Add(b.timeout)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b.mu.Lock()
		room, err := b.sampleLocked(nil)
		if err == nil && room >= bytes && ctx.Err() == nil {
			lease := &diskLease{budget: b, limit: bytes, dirs: make(map[string]struct{})}
			b.leases[lease] = struct{}{}
			b.mu.Unlock()
			return lease, nil
		}
		refused := err != nil || !wait || !time.Now().Before(deadline)
		if refused && ctx.Err() == nil {
			b.logRefusal(diskReason(err, "reserve"), diskTrace(ctx), bytes, 0)
		}
		b.mu.Unlock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if refused {
			return nil, errDiskFull
		}
		if waiting != nil {
			waiting()
			waiting = nil
		}
		timer := time.NewTimer(min(b.poll, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (l *diskLease) release() {
	if l == nil {
		return
	}
	l.budget.mu.Lock()
	defer l.budget.mu.Unlock()
	l.closed = true
	l.reapLocked()
}

func (l *diskLease) reconcile() {
	if l != nil {
		l.budget.mu.Lock()
		l.reapLocked()
		l.budget.mu.Unlock()
	}
}

func (l *diskLease) reapLocked() {
	for dir := range l.dirs {
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			delete(l.dirs, dir)
		}
	}
	if l.closed && l.quarantine == nil && len(l.dirs) == 0 && l.writer == nil {
		delete(l.budget.leases, l)
	}
}

func (l *diskLease) track(dir string) {
	if l != nil {
		l.budget.mu.Lock()
		l.dirs[dir] = struct{}{}
		l.budget.leases[l] = struct{}{}
		l.budget.mu.Unlock()
	}
}

func diskTrace(ctx context.Context) string {
	if op := mediaOperationFromContext(ctx); op != nil {
		return op.id
	}
	return ""
}

func (b *diskBudget) logRefusal(reason, trace string, requested, used int64) {
	slog.Warn("disk_refusal", "reason", reason, "trace_id", trace, "free_bytes", b.lastFree, "floor_bytes", b.floor, "pending_bytes", b.pending, "requested_bytes", requested, "used_bytes", used)
}

func (l *diskLease) stop(reason string, requested, used int64) {
	w := l.writer
	if !w.failed {
		l.budget.logRefusal(reason, w.trace, requested, used)
		w.failed = true
		w.cancel(errDiskFull)
	}
}

// Only the owner can declare a workspace quiescent. No scan of a live writer
// can credit bytes: it can see both an old file and its replacement even when
// Statfs saw only one. Quiescence changes under mu, before mutation resumes.
func (b *diskBudget) sampleLocked(checkpoint *diskLease) (int64, error) {
	type observation struct {
		lease *diskLease
		used  int64
		idle  bool
	}
	var writers []observation
	var pending int64
	for lease := range b.leases {
		lease.reapLocked()
		if q := lease.quarantine; q != nil {
			// Even after owner cleanup, an unlinked file may still be open for writes.
			pending += lease.limit
			if !q.retry.IsZero() && !time.Now().Before(q.retry) {
				q.retry = time.Time{}
				go lease.recheckGroup(q)
			}
			continue
		}
		if lease.closed && lease.writer == nil {
			continue
		}
		pending += lease.limit
		w := lease.writer
		if w == nil {
			continue
		}
		used, err := diskAllocated(lease.dirs)
		if err != nil {
			if !w.failed {
				log.Printf("measure download workspace: %v", err)
				lease.stop("workspace_stat", lease.limit, 0)
			}
			used = 0
		}
		idle := !w.failed && (w.idle || lease == checkpoint)
		if idle {
			pending -= min(lease.limit, used)
		}
		writers = append(writers, observation{lease, used, idle})
	}
	free, err := b.free()
	if err != nil {
		log.Printf("disk space check: %v", err)
	}
	b.lastFree, b.pending = free, pending
	room := free - b.floor - pending
	stopping, newStop := false, false
	for _, obs := range writers {
		lease, w := obs.lease, obs.lease.writer
		if !w.failed {
			if err != nil {
				if !w.idle {
					lease.stop("statfs", lease.limit, obs.used)
				}
			} else if extra := obs.used - lease.limit; extra > 0 {
				// At a checkpoint the growth is already paid for in Statfs.
				if obs.idle {
					extra = 0
				}
				if room < extra {
					lease.stop("growth", lease.limit+extra, obs.used)
					newStop = true
					if obs.idle {
						room -= min(lease.limit, obs.used)
					}
				} else {
					lease.limit = obs.used
					room -= extra
				}
			}
		}
		stopping = stopping || w.failed
	}
	for _, obs := range writers {
		w := obs.lease.writer
		// Stop the overrun first. While it unwinds, stop other writers only
		// if they're still growing under pressure. Don't stop read-only work.
		if free < b.floor && !obs.idle && (!stopping || !newStop && obs.used > w.used) {
			obs.lease.stop("floor", obs.lease.limit, obs.used)
		}
		w.used = obs.used
	}
	return room, err
}

func diskAllocated(dirs map[string]struct{}) (int64, error) {
	var bytes int64
	seen := make(map[[2]uint64]bool)
	for dir := range dirs {
		err := filepath.WalkDir(dir, func(_ string, ent os.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil // Writers can rename a fragment while it is being sampled.
			}
			if err != nil || !ent.Type().IsRegular() {
				return err
			}
			info, err := ent.Info()
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			stat := info.Sys().(*syscall.Stat_t)
			id := [2]uint64{uint64(stat.Dev), stat.Ino}
			if !seen[id] {
				seen[id] = true
				bytes += stat.Blocks * 512
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return bytes, nil
}

// Transfer a part's allowance, never its cancellation. The grant belongs to
// the actual writer, including a source flight that outlives its first caller.
func monitorDiskWrite(ctx context.Context, dir string, estimate int64) (context.Context, func() error, error) {
	scope := diskScopeFrom(ctx)
	b, part := scope.budget, scope.lease
	if b == nil {
		return ctx, func() error { return nil }, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	limit := max(estimate, 1)
	if part != nil && !part.closed && part.writer == nil && part.limit > 0 {
		free, err := b.free()
		if err != nil || free < b.floor {
			b.lastFree = free
			b.logRefusal(diskReason(err, "floor"), diskTrace(ctx), limit, 0)
			return ctx, nil, errDiskFull
		}
		limit = min(limit, part.limit)
		part.limit -= limit
	} else if room, err := b.sampleLocked(nil); err != nil || room < limit {
		b.logRefusal(diskReason(err, "admission"), diskTrace(ctx), limit, 0)
		return ctx, nil, errDiskFull
	}
	lease := &diskLease{budget: b, limit: limit, dirs: map[string]struct{}{dir: {}}}
	work, cancel := context.WithCancelCause(context.WithValue(ctx, diskScopeKey{}, diskScope{budget: b, lease: lease, dir: dir}))
	lease.writer = &diskWriter{cancel: cancel, trace: diskTrace(ctx)}
	b.leases[lease] = struct{}{}
	b.active++
	if !b.monitoring {
		b.monitoring = true
		go b.monitor()
	}
	return work, func() error {
		b.mu.Lock()
		if work.Err() == nil && !lease.writer.idle {
			b.sampleLocked(lease)
		}
		cause := context.Cause(work)
		lease.writer = nil
		b.active--
		lease.closed = true
		lease.reapLocked()
		if q := lease.quarantine; q != nil {
			time.AfterFunc(diskSampleInterval, func() { lease.recheckGroup(q) })
		}
		b.mu.Unlock()
		cancel(nil)
		if errors.Is(cause, errDiskFull) || errors.Is(cause, errGroupUnresolved) {
			return cause
		}
		return nil
	}, nil
}

func (b *diskBudget) monitor() {
	ticker := time.NewTicker(diskSampleInterval)
	defer ticker.Stop()
	for range ticker.C {
		b.mu.Lock()
		if b.active == 0 {
			b.monitoring = false
			b.mu.Unlock()
			return
		}
		b.sampleLocked(nil)
		b.mu.Unlock()
	}
}

// Call only after the writing process group has stopped or the sole
// in-process writer is synchronously paused. No other owner can mutate dir.
// With idle, this guarantee lasts until resumeDiskWrite or startDiskWrite.
func diskCheckpoint(ctx context.Context, idle bool) error {
	scope := diskScopeFrom(ctx)
	if scope.dir != "" && ctx.Err() == nil {
		scope.budget.mu.Lock()
		if scope.lease.quarantine != nil {
			scope.budget.mu.Unlock()
			return firstError(context.Cause(ctx), errGroupUnresolved)
		}
		scope.lease.writer.idle = idle
		scope.budget.sampleLocked(scope.lease)
		scope.budget.mu.Unlock()
	}
	if cause := context.Cause(ctx); errors.Is(cause, errDiskFull) || errors.Is(cause, errGroupUnresolved) {
		return cause
	}
	return nil
}

func checkpointDiskWrite(ctx context.Context) error { return diskCheckpoint(ctx, true) }

// Invalidate credit before changing a quiescent workspace, including cleanup.
func resumeDiskWrite(ctx context.Context) {
	scope := diskScopeFrom(ctx)
	if scope.dir != "" {
		scope.budget.mu.Lock()
		scope.lease.writer.idle = false
		scope.budget.mu.Unlock()
	}
}

func startDiskWrite(ctx context.Context) error {
	scope := diskScopeFrom(ctx)
	if scope.dir != "" {
		b := scope.budget
		b.mu.Lock()
		if scope.lease.quarantine != nil {
			b.mu.Unlock()
			return firstError(context.Cause(ctx), errGroupUnresolved)
		}
		w := scope.lease.writer
		w.idle = false
		if ctx.Err() == nil {
			if free, err := b.free(); err != nil || free < b.floor {
				b.lastFree = free
				scope.lease.stop(diskReason(err, "floor"), scope.lease.limit, w.used)
			}
		}
		b.mu.Unlock()
	}
	return context.Cause(ctx)
}

func diskSpaceError(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

func diskCommandError(ctx context.Context, err error, stderr string) error {
	if diskErr := diskCheckpoint(ctx, false); diskErr != nil {
		return diskErr
	}
	scope := diskScopeFrom(ctx)
	if scope.dir != "" && err != nil && ctx.Err() == nil {
		msg := strings.ToLower(stderr)
		if diskSpaceError(err) || strings.Contains(msg, "no space left on device") || strings.Contains(msg, "disk quota exceeded") {
			scope.budget.mu.Lock()
			scope.lease.stop("enospc_or_quota", scope.lease.limit, scope.lease.writer.used)
			scope.budget.mu.Unlock()
			return context.Cause(ctx)
		}
	}
	return nil
}

func estimateTrackBytes(seconds int, format, quality string) int64 {
	if seconds <= 0 {
		seconds = averageTrackSeconds
	}
	return estimateAudioSize(seconds, format, quality)
}

// estimateSelectionBytes estimates the audio size of the tracks start to end (1-based) of a
// playlist selection: the known length of each track, or an average track without one.
func estimateSelectionBytes(preview mediaPreview, start, end int, format, quality string) int64 {
	var total int64
	for position := start; position <= end; position++ {
		seconds := 0
		if position >= 1 && position <= len(preview.Tracks) {
			seconds = preview.Tracks[position-1].Seconds
		}
		total += estimateTrackBytes(seconds, format, quality)
	}
	return total
}

// playlistZIPBatchSize is the number of tracks downloaded and packed per ZIP batch: as many
// average tracks as fit in playlistZIPBatchBytes, from playlistBatchTracks to
// playlistZIPBatchTracks, so a lossless batch takes about as much disk as an MP3 one.
func playlistZIPBatchSize(format, quality string) int {
	size := int(playlistZIPBatchBytes / estimateAudioSize(averageTrackSeconds, format, quality))
	return min(max(size, playlistBatchTracks), playlistZIPBatchTracks)
}

func diskReason(err error, reason string) string {
	if err != nil {
		return "statfs"
	}
	return reason
}

// Refine the grant when yt-dlp learns the duration of a fast-preview track.
// The child may already be writing. Never credit observed files here.
func growMediaGrant(ctx context.Context, peak int64) {
	scope := diskScopeFrom(ctx)
	b, l := scope.budget, scope.lease
	if b == nil || l == nil || scope.dir == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if ctx.Err() != nil || l.closed || l.writer == nil || l.quarantine != nil || peak <= l.limit {
		return
	}
	room, err := b.sampleLocked(nil)
	if l.writer.failed || peak <= l.limit {
		return
	}
	if err != nil || room < peak-l.limit {
		l.stop(diskReason(err, "before_transfer"), peak, l.writer.used)
		return
	}
	l.limit = peak
}
