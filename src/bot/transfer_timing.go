package main

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// Only requested for a single YouTube download. Never retain the timestamp,
// arbitrary provider labels, or the underlying media URL in the report.
const streamInfoTemplate = "before_dl:" + mediaEventPrefix + "stream:%(available_at)j:%(acodec)j"

// These fixed stdout markers carry no input data. pre_process runs after
// extraction, video after format selection, and before_dl after thumbnail IO.
const extractMetadataTemplate = "pre_process:" + mediaEventPrefix + "metadata"

type extractTiming struct {
	ready, metadata, selected time.Time
	invalid                   bool
	profileSeen               bool
	profile                   *youtubeProfile
}

func (t *extractTiming) mark(event string, now time.Time) {
	switch {
	case event == "ready" && t.ready.IsZero() && t.metadata.IsZero():
		t.ready = now
	case event == "metadata" && t.metadata.IsZero():
		t.metadata = now
	case event == "selected" && !t.metadata.IsZero() && t.selected.IsZero():
		t.selected = now
	default:
		t.invalid = true // Do not mix duplicate or out-of-order selections.
	}
}

func (e *downloadEvents) extractDetails() {
	t := e.preparation
	if t == nil || t.invalid || t.selected.IsZero() {
		return
	}
	// Only the embedded MP3 processors emit a startup marker. Don't add a
	// mandatory plugin to other formats or call the combined time network IO.
	if t.ready.IsZero() {
		e.elapsed("extract_to_metadata", t.metadata.Sub(e.preparedAt), 0)
	} else {
		e.elapsed("extract_startup", t.ready.Sub(e.preparedAt), 0)
		e.elapsed("extract_metadata", t.metadata.Sub(t.ready), 0)
		e.timing.props.profile = t.profile
		if p := t.profile; p != nil {
			if p.requests > 0 {
				e.elapsed("extract_http_open", p.http, 0)
			}
			mediaOperationFromContext(e.ctx).observeAlbumDeno(p.denoStats)
			if p.deno > 0 {
				e.elapsed("extract_deno", p.deno, 0)
			}
			if p.pot > 0 {
				e.elapsed("extract_pot", p.pot, 0)
			}
		}
	}
	e.elapsed("extract_selection", t.selected.Sub(t.metadata), 0)
	e.elapsed("extract_assets", e.transferAt.Sub(t.selected), 0)
}

type streamProperties struct {
	seconds int
	codec   string
	split   bool
	profile *youtubeProfile
}

type transferTiming struct {
	props              streamProperties
	single             bool
	availableAt        float64
	cover              time.Duration
	first              time.Duration
	firstSeen, firstOK bool
	blockSeen, blockOK bool
	headers, body      time.Duration
}

func (t *transferTiming) readStream(data string) {
	hint, codec, ok := strings.Cut(data, ":")
	if !ok {
		return
	}
	t.single = true
	if at, err := strconv.ParseFloat(hint, 64); err == nil && at > 0 && at < 1e11 {
		t.availableAt = at
	}
	switch codec {
	case `"opus"`, `"vorbis"`, `"mp3"`, `"flac"`, `"aac"`:
		t.props.codec = strings.Trim(codec, `"`)
	case `"mp4a.40.2"`, `"mp4a.40.5"`:
		t.props.codec = "aac"
	}
}

func progressElapsed(raw string) (time.Duration, bool) {
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(seconds >= 0 && seconds < 86400) {
		return 0, false
	}
	return time.Duration(math.Round(seconds * float64(time.Second))), true
}

func (e *downloadEvents) elapsed(stage string, d time.Duration, size int64) {
	logMediaElapsed(e.ctx, stage, e.source, d, size, true, "format", e.format, "quality", e.quality)
}

// progress.elapsed starts inside the downloader, after any site-imposed
// delay. Its first positive-byte report is a block, not a TCP first byte.
func (e *downloadEvents) transferDetails(wall time.Duration, raw string) {
	t := e.timing
	total, ok := progressElapsed(raw)
	if !t.single || !ok || total > wall {
		return
	}
	before := wall - total
	e.elapsed("transfer_setup", before, 0)
	// FileDownloader uses available_at - int(time.time()) after before_dl.
	// Only suggest a site delay when it also matches the observed gap after
	// cover conversion. Never infer one from a long pause alone.
	start := e.transferAt.Add(t.cover).Unix()
	if seconds := t.availableAt - float64(start); seconds > 0 && seconds < 86400 {
		hint := time.Duration(seconds * float64(time.Second))
		if gap := before - t.cover; gap > 0 && (gap-hint).Abs() <= 100*time.Millisecond {
			e.elapsed("transfer_availability", min(gap, hint), 0)
		}
	}
	if t.firstOK && t.first <= total {
		e.elapsed("transfer_first_block", t.first, 0)
		// Hook clocks differ by progress formatting and two truncated ms.
		// Suppress a mismatch rather than invent a network measurement.
		if t.blockOK && t.headers <= t.first && (t.headers+t.body-t.first).Abs() <= 25*time.Millisecond {
			e.elapsed("transfer_headers", t.headers, 0)
			e.elapsed("transfer_body", min(t.body, t.first-t.headers), 0)
		}
		e.elapsed("transfer_remaining", total-t.first, 0)
	}
}

func (e *downloadEvents) processorDetails(raw string) {
	stage, value, ok := strings.Cut(raw, ":")
	ms, err := strconv.ParseInt(value, 10, 64)
	if !ok || err != nil || ms < 0 || ms >= 24*time.Hour.Milliseconds() || !e.timing.single {
		return
	}
	d := time.Duration(ms) * time.Millisecond
	switch stage {
	case "cover_convert":
		if e.transferAt.IsZero() {
			return
		}
		e.timing.cover = d
	case "cover_async", "tags_cover", "mp3_finish", "audio_extract", "audio_tags", "cover_embed", "mp3_encode":
		if e.postAt.IsZero() {
			return
		}
	default:
		return
	}
	e.elapsed(stage, d, 0)
}
