package main

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The slash prevents yt-dlp's --print shorthand from treating this literal
// marker as a metadata field (which would print "NA").
const mediaEventPrefix = "__MUSICBOT_EVENT__/"

// yt-dlp's own hooks delimit transfer and postprocessing without logging its
// URLs or retaining progress output. Each process handles its playlist in order.
type downloadEvents struct {
	youtubeTimer                   *time.Timer
	mu                             sync.Mutex
	ctx                            context.Context
	source, format, quality        string
	preparedAt, transferAt, postAt time.Time
	size, transferred              int64
	line                           []byte
	preparation                    *extractTiming
	timing                         transferTiming
}

// Pipes may split a line at any byte. Each pipe needs its own line buffer;
// only complete events may enter the shared state machine.
type downloadEventStream struct {
	events *downloadEvents
	line   []byte
}

func (e *downloadEvents) stream() *downloadEventStream { return &downloadEventStream{events: e} }

func (s *downloadEventStream) Write(p []byte) (int, error) {
	s.events.mu.Lock()
	defer s.events.mu.Unlock()
	for _, b := range p {
		if b == '\n' || b == '\r' {
			s.events.event(strings.TrimSpace(string(s.line)))
			s.line = s.line[:0]
		} else if len(s.line) < 4096 {
			s.line = append(s.line, b)
		}
	}
	return len(p), nil
}

func (s *downloadEventStream) close() {
	s.events.mu.Lock()
	defer s.events.mu.Unlock()
	if len(s.line) > 0 {
		s.events.event(strings.TrimSpace(string(s.line)))
		s.line = nil
	}
}

type youtubeTransferTimerKey struct{}

var errYouTubeStalled = errors.New("YouTube audio transfer timed out")

// One first-byte deadline covers extraction and all client retries of a single
// video. Advancing byte counts extend it; encoding and tagging are not network I/O.
func withYouTubeTransferBudget(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	timer := time.AfterFunc(time.Minute, func() { cancel(errYouTubeStalled) })
	return context.WithValue(ctx, youtubeTransferTimerKey{}, timer), func() { timer.Stop(); cancel(nil) }
}

func newDownloadEvents(ctx context.Context, args []string) *downloadEvents {
	e := &downloadEvents{ctx: ctx, preparedAt: time.Now()}
	e.youtubeTimer, _ = ctx.Value(youtubeTransferTimerKey{}).(*time.Timer)
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--print":
			if args[i+1] == extractMetadataTemplate {
				e.preparation = &extractTiming{}
			}
		case "--":
			e.source = sourceHost(args[i+1])
		case "--audio-format":
			e.format = args[i+1]
		case "--audio-quality":
			e.quality = strings.TrimSuffix(args[i+1], "K")
			if e.quality == "0" {
				e.quality = "best"
			}
		}
	}
	return e
}

func (e *downloadEvents) Write(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, b := range p {
		if b == '\n' || b == '\r' {
			e.event(strings.TrimSpace(string(e.line)))
			e.line = e.line[:0]
		} else if len(e.line) < 4096 {
			e.line = append(e.line, b)
		}
	}
	return len(p), nil
}

func (e *downloadEvents) stage(name string, at time.Time, size int64, ok bool) {
	if !at.IsZero() {
		logMediaStageContext(e.ctx, name, e.source, at, size, ok, "format", e.format, "quality", e.quality)
	}
}

func (e *downloadEvents) event(line string) {
	if !strings.HasPrefix(line, mediaEventPrefix) {
		return
	}
	event := strings.TrimPrefix(line, mediaEventPrefix)
	switch {
	case strings.HasPrefix(event, "space:"):
		e.refineDiskEstimate(strings.TrimPrefix(event, "space:"))
	case e.preparation != nil && (event == "ready" || event == "metadata" || event == "selected"):
		e.preparation.mark(event, time.Now())
	case e.preparation != nil && strings.HasPrefix(event, "profile:"):
		t := e.preparation
		if !t.metadata.IsZero() && t.selected.IsZero() && !t.profileSeen {
			t.profile = parseYouTubeProfile(strings.TrimPrefix(event, "profile:"))
		} else {
			t.profile = nil
		}
		t.profileSeen = true
	case e.timing.single && !e.transferAt.IsZero() && strings.HasPrefix(event, "block:"):
		t := &e.timing
		if v, ok := profileNumbers(strings.TrimPrefix(event, "block:"), 2); ok && !t.blockSeen {
			t.headers = time.Duration(v[0]) * time.Millisecond
			t.body = time.Duration(v[1]) * time.Millisecond
			t.blockOK = true
		} else {
			t.blockOK = false
		}
		t.blockSeen = true
	case event == "transfer":
		e.timing = transferTiming{}
		e.transferAt = time.Now()
		if !e.preparedAt.IsZero() {
			e.elapsed("source_extract", e.transferAt.Sub(e.preparedAt), 0)
			e.extractDetails()
		}
		e.preparation = nil
		e.preparedAt = time.Time{}
	case strings.HasPrefix(event, "stream:") && !e.transferAt.IsZero():
		e.timing.readStream(strings.TrimPrefix(event, "stream:"))
	case strings.HasPrefix(event, "downloading:"):
		raw, elapsed, _ := strings.Cut(strings.TrimPrefix(event, "downloading:"), ":")
		if size, err := strconv.ParseInt(raw, 10, 64); err == nil && size > e.transferred {
			e.transferred = size
			if !e.transferAt.IsZero() && !e.timing.firstSeen {
				e.timing.firstSeen = true
				e.timing.first, e.timing.firstOK = progressElapsed(elapsed)
			}
			if e.youtubeTimer != nil && !e.transferAt.IsZero() {
				e.youtubeTimer.Reset(30 * time.Second)
			}
		}
	case strings.HasPrefix(event, "finished:"):
		raw, elapsed, _ := strings.Cut(strings.TrimPrefix(event, "finished:"), ":")
		size, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || size < 0 || e.transferAt.IsZero() {
			return
		}
		if e.youtubeTimer != nil {
			e.youtubeTimer.Stop()
		}
		e.size = size
		e.postAt = time.Now()
		wall := e.postAt.Sub(e.transferAt)
		e.elapsed("source_transfer", wall, e.size)
		e.transferDetails(wall, elapsed)
		e.transferAt = time.Time{}
	case strings.HasPrefix(event, "pp:"):
		e.processorDetails(strings.TrimPrefix(event, "pp:"))
	case strings.HasPrefix(event, "mp3_overlap:") && !e.postAt.IsZero():
		ms, err := strconv.ParseInt(strings.TrimPrefix(event, "mp3_overlap:"), 10, 64)
		if err == nil && ms >= 0 && ms < 24*time.Hour.Milliseconds() {
			e.elapsed("mp3_overlap", time.Duration(ms)*time.Millisecond, 0)
		}
	case event == "split" && !e.postAt.IsZero() && e.timing.single:
		e.timing.props.split = true
	case event == "complete":
		if op := mediaOperationFromContext(e.ctx); op != nil && e.timing.single && !e.postAt.IsZero() && op.tracks == 1 {
			props := e.timing.props
			op.stream.Store(&props)
		}
		e.stage("source_postprocess", e.postAt, 0, true)
		e.postAt = time.Time{}
		e.preparedAt = time.Now()
	}
}

func (e *downloadEvents) close(ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(bytes.TrimSpace(e.line)) > 0 {
		e.event(string(e.line))
	}
	if !ok {
		e.stage("source_extract", e.preparedAt, 0, false)
		e.stage("source_transfer", e.transferAt, e.size, false)
		e.stage("source_postprocess", e.postAt, 0, false)
	}
}

// watchSlowTransfer only runs when a different route is available. It does
// not constrain a healthy large download or interrupt FFmpeg postprocessing.
func (e *downloadEvents) watchSlowTransfer(ctx context.Context, cancel context.CancelCauseFunc, window, startup time.Duration, minBytesPerSecond float64, cause error) {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var windowStart time.Time
		var previous int64
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				e.mu.Lock()
				transfer, preparing, bytes := e.transferAt, e.preparedAt, e.transferred
				e.mu.Unlock()
				if transfer.IsZero() {
					if windowStart.IsZero() && !preparing.IsZero() && now.Sub(preparing) >= startup {
						cancel(cause)
						return
					}
					continue
				}
				if windowStart.IsZero() {
					windowStart = transfer
				}
				if elapsed := now.Sub(windowStart); elapsed >= window {
					if float64(bytes-previous)/elapsed.Seconds() < minBytesPerSecond {
						cancel(cause)
						return
					}
					windowStart, previous = now, bytes
				}
			}
		}
	}()
}

// Only print numeric metadata, never the download URL.
const diskEstimateTemplate = "before_dl:" + mediaEventPrefix + "space:%(duration)j:%(filesize,filesize_approx)j"

func (e *downloadEvents) refineDiskEstimate(data string) {
	duration, size, ok := strings.Cut(data, ":")
	seconds, err := strconv.ParseFloat(duration, 64)
	if !ok || err != nil || !(seconds > 0 && seconds <= math.MaxInt32) {
		return
	}
	format := e.format
	if format == "vorbis" {
		format = "ogg"
	}
	e.timing.props.seconds = int(math.Round(seconds))
	output := estimateTrackBytes(int(math.Ceil(seconds)), format, e.quality)
	source, err := strconv.ParseFloat(size, 64)
	peak := diskBatchFactor * output
	if err == nil && source > 0 && source < math.MaxInt64/2 {
		peak = max(peak, int64(math.Ceil(source))+output)
	}
	growMediaGrant(e.ctx, peak)
}
