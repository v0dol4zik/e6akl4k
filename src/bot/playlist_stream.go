package main

import (
	"context"
	"errors"
	"strconv"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
)

// Two is the smallest Telegram audio album.
const firstPlaylistGroup = 2

func (a *app) streamablePlaylist(pending pendingURL) bool {
	start, count := max(pending.RangeStart, 1), selectedTrackCount(pending)
	if !pending.Preview.IsPlaylist || len(pending.Batch) != 0 || pending.Delivery == "zip" || count <= firstPlaylistGroup {
		return false
	}
	if count <= playlistBatchTracks && !a.cfg.ShortPlaylistStream {
		return false
	}
	if searchedTracklist(pending.Preview) {
		return true
	}
	if !hasPlaylistSnapshot(pending.Preview, start, start+count-1) {
		return false
	}
	// Keep the part-local alias map when several positions share one session.
	seen := make(map[string]bool)
	for _, track := range pending.Preview.PlaylistSnapshot[start-1 : start-1+count] {
		if track.ID != "" && seen[track.ID] {
			return false
		}
		seen[track.ID] = true
	}
	return true
}

// Prepare continuously across Telegram album boundaries. The consumer owns at
// most ten tracks and the worker window holds at most another ten.
func (a *app) streamPlaylist(ctx context.Context, chatID int64, pending pendingURL, format, quality, lang string, reporter *statusReporter) (deliveryReport, error) {
	if reporter == nil {
		reporter = &statusReporter{ctx: ctx}
	}
	ctx = withStatusReporter(ctx, reporter)
	start, count := max(pending.RangeStart, 1), selectedTrackCount(pending)
	last := start + count - 1
	var admission trackAdmission
	var report deliveryReport
	var diskErr error
	group := make([]downloadResult, 0, playlistBatchTracks)
	defer func() { a.downloader.clearSessions(group) }()
	skip := make([]bool, count)
	for i := range skip {
		skip[i] = receiptFrom(ctx).sent(start + i)
	}
	queued := func(position int) { reporter.stage(locale.Text("queued", lang, "position", strconv.Itoa(position))) }
	width := min(a.cfg.BatchDownloadWorkers, a.cfg.DownloadWorkers)
	searched := searchedTracklist(pending.Preview)
	if searched {
		width = min(width, a.cfg.LookupWorkers+a.cfg.LookupQueueSize)
	}
	prepare := func(ctx context.Context, i int) preparedTrack {
		position := start + i
		if skip[i] {
			return preparedTrack{results: []downloadResult{{}}}
		}
		if searched {
			return a.prepareTracklistPosition(ctx, pending.Preview.Tracks, position, last, format, quality, lang, true, &admission, reporter)
		}
		if i%playlistBatchTracks == 0 {
			reporter.stage(locale.Text("download_batch", lang, "start", strconv.Itoa(position), "end", strconv.Itoa(min(last, position+playlistBatchTracks-1)), "total", strconv.Itoa(last)))
		}
		track := pending.Preview.PlaylistSnapshot[position-1]
		if track.ID == "" {
			return preparedTrack{results: []downloadResult{{Title: track.Title, Error: locale.Text("playlist_track_unavailable", lang)}}}
		}
		item := track.item(a.cfg.YouTubeSingleExtract)
		if cached, ok := a.cachedPlaylistResult(ctx, pending, item, format, quality); ok {
			return preparedTrack{results: []downloadResult{cached}}
		}
		prepared := a.prepareBatchSource(ctx, item, format, quality, &admission, queued)
		if errors.Is(prepared.err, queue.ErrFull) || errors.Is(prepared.err, errDiskFull) || ctx.Err() != nil {
			return prepared
		}
		if prepared.err != nil || len(prepared.results) != 1 {
			a.downloader.clearSessions(prepared.results)
			reason := locale.Text("unknown_error", lang)
			if prepared.err != nil {
				reason = prepared.err.Error()
			}
			return preparedTrack{results: []downloadResult{{Title: track.Title, Artist: track.Artist, URL: item.URL, Error: reason}}}
		}
		if prepared.results[0].URL == "" {
			prepared.results[0].URL = item.URL
		}
		return prepared
	}
	err := a.windowedTracks(ctx, count, width, playlistBatchTracks, prepare, func(i int, track preparedTrack) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var result downloadResult
		switch {
		case errors.Is(track.err, errDiskFull):
			diskErr = errDiskFull
			result.diskFull = true
		case track.err != nil:
			return track.err
		default:
			result = track.results[0]
			track.results[0].Session = "" // Transfer ownership to the outgoing album.
		}
		result.Position, result.Total = start+i, last
		group = append(group, result)
		if i+1 != firstPlaylistGroup && len(group) < playlistBatchTracks && i+1 < count {
			return nil
		}
		sent, err := a.sendResultsIndividuallyWithSummary(chatID, group, format, lang, false, reporter)
		group = group[:0]
		report.add(sent)
		if sent.Interrupted {
			return ctx.Err()
		}
		if errors.Is(err, errDiskFull) {
			diskErr = err
			return nil
		}
		return err
	})
	return report, firstError(err, diskErr)
}
