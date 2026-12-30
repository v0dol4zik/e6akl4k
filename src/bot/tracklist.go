package main

import (
	"context"
	"errors"
	"html"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// tracklistExtractor marks a playlist preview whose tracks are known only by artist and title: a
// Deezer or Yandex Music collection or a list pasted as text. Every selected track is searched on
// YouTube and its best match is downloaded.
const tracklistExtractor = "tracklist"

// tracklistSearchTimeout bounds the YouTube search of one tracklist entry.
const tracklistSearchTimeout = 30 * time.Second

func searchedTracklist(preview mediaPreview) bool {
	return preview.IsPlaylist && preview.Extractor == tracklistExtractor
}

// downloadPlaylistRange prepares a playlist part under the global download
// gate. Snapshots and searched tracklists use individual per-track slots;
// native playlists can split a part into two independent ranges.
func (a *app) downloadPlaylistRange(ctx context.Context, pending pendingURL, format, quality, lang string, start, end int, reporter *statusReporter) ([]downloadResult, error) {
	queued := func(position int) {
		reporter.stage(locale.Text("queued", lang, "position", strconv.Itoa(position)))
	}
	if !searchedTracklist(pending.Preview) {
		if hasPlaylistSnapshot(pending.Preview, start, end) {
			return a.downloadSnapshotRange(ctx, pending, format, quality, lang, start, end, queued)
		}
		if a.canSplitNativePart(pending, start, end) {
			return a.downloadNativePart(ctx, pending, format, quality, start, end, queued)
		}
		return a.runDownloadRangeQueuedWithPreview(ctx, pending.URL, format, quality, start, end, pending.Preview, queued, nil)
	}
	last := pending.RangeEnd
	if last <= 0 || last > pending.Preview.TrackCount {
		last = pending.Preview.TrackCount
	}
	return a.downloadTracklistRangeWithCache(ctx, pending.Preview.Tracks, format, quality, lang, start, end, last, reporter, pending.Delivery != "zip")
}

// downloadTracklistRange searches the tracks start to end (1-based) of a tracklist on YouTube
// with bounded parallelism and downloads the best match of each. A track that is not found or fails to download
// becomes a failed result, so the rest of the list still downloads; last is the final track of
// the whole selection, shown in the progress.
func (a *app) downloadTracklistRange(ctx context.Context, tracks []exportTrack, format, quality, lang string, start, end, last int, reporter *statusReporter) ([]downloadResult, error) {
	return a.downloadTracklistRangeWithCache(ctx, tracks, format, quality, lang, start, end, last, reporter, false)
}

func (a *app) downloadTracklistRangeWithCache(ctx context.Context, tracks []exportTrack, format, quality, lang string, start, end, last int, reporter *statusReporter, cache bool) ([]downloadResult, error) {
	results := make([]downloadResult, 0, max(end-start+1, 0))
	var admission trackAdmission
	var diskErr error
	width := min(a.cfg.BatchDownloadWorkers, a.cfg.DownloadWorkers, a.cfg.LookupWorkers+a.cfg.LookupQueueSize)
	err := a.windowedTracks(ctx, max(end-start+1, 0), width, playlistBatchTracks, func(ctx context.Context, i int) preparedTrack {
		if receiptFrom(ctx).sent(start + i) {
			return preparedTrack{results: []downloadResult{{Position: start + i, Total: last}}}
		}
		return a.prepareTracklistPosition(ctx, tracks, start+i, last, format, quality, lang, cache, &admission, reporter)
	}, func(_ int, track preparedTrack) error {
		if errors.Is(track.err, errDiskFull) {
			diskErr = track.err
			if cache {
				// Individual delivery counts each refusal and can still serve
				// later cache hits, even after a whole part was denied.
				refused := track.results[0]
				refused.diskFull = true
				results = append(results, refused)
			}
			return nil
		}
		if track.err != nil {
			return track.err
		}
		results = append(results, track.results...)
		// Transfer ownership to the returned album instead of pipeline cleanup.
		for i := range track.results {
			track.results[i].Session = ""
		}
		return nil
	})
	if err != nil {
		a.downloader.clearSessions(results)
		return nil, err
	}
	return results, diskErr
}

func (a *app) prepareTracklistPosition(ctx context.Context, tracks []exportTrack, position, last int, format, quality, lang string, cache bool, admission *trackAdmission, reporter *statusReporter) preparedTrack {
	var track exportTrack
	if position >= 1 && position <= len(tracks) {
		track = tracks[position-1]
	}
	reporter.stage(locale.Text("tracklist_progress", lang, "current", strconv.Itoa(position), "total", strconv.Itoa(last), "title", html.EscapeString(shortenRunes(track.line(), 80))))
	result, err := a.prepareTracklistTrack(ctx, track, format, quality, lang, cache, admission)
	result.Position, result.Total = position, last
	return preparedTrack{results: []downloadResult{result}, err: err}
}

// Ordinary source failures name the list entry. Queue and disk errors stay typed.
func (a *app) prepareTracklistTrack(ctx context.Context, track exportTrack, format, quality, lang string, cache bool, admission *trackAdmission) (downloadResult, error) {
	line := track.line()
	failed := downloadResult{Title: track.Title, Artist: track.Artist, DurationSeconds: track.Seconds}
	query := strings.TrimSpace(strings.TrimSpace(track.Artist) + " " + strings.TrimSpace(track.Title))
	if query == "" {
		failed.Error = locale.Text("unknown_error", lang)
		return failed, nil
	}
	searchCtx, cancel := context.WithTimeout(ctx, tracklistSearchTimeout)
	candidates, err := a.runRankedLookup(searchCtx, query, track.Seconds)
	cancel()
	if errors.Is(err, queue.ErrFull) {
		return downloadResult{}, err
	}
	if err == nil && len(candidates) == 0 {
		err = errNothingFound
	}
	if err != nil {
		if errors.Is(err, errNothingFound) {
			failed.Error = locale.Text("tracklist_not_found", lang, "track", line)
		} else {
			failed.Error = locale.Text("tracklist_search_failed", lang, "track", line, "error", err.Error())
		}
		return failed, nil
	}
	candidate := candidates[0]
	failed.URL = candidate.URL
	preview := mediaPreview{URL: candidate.URL, SourceID: candidate.SourceID, Extractor: candidate.Extractor, Title: candidate.Title, Artist: candidate.Artist, Duration: candidate.Duration, DurationSeconds: inlineDurationSeconds(candidate.Duration), TrackCount: 1}
	if direct, ok := a.directYouTubePreview(candidate.URL, format, quality); ok {
		preview.direct, preview.SourceID = direct.direct, direct.SourceID
	}
	if cache {
		if cached, ok := a.cachedResult(ctx, pendingURL{URL: candidate.URL, Preview: preview}, format, quality); ok {
			return cached, nil
		}
	}
	results, err := a.prepareSource(ctx, pendingURL{URL: candidate.URL, Preview: preview}, format, quality, func(ctx context.Context) ([]downloadResult, error) {
		slot, err := admission.acquire(ctx, a, nil, candidate.URL, format, quality)
		if err != nil {
			return nil, err
		}
		defer slot()
		return a.downloader.downloadRangeWithPreview(withDiskBudget(ctx, a.disk), candidate.URL, format, quality, 0, 0, preview, nil)
	})
	if err != nil || len(results) == 0 {
		a.downloader.clearSessions(results)
		if errors.Is(err, queue.ErrFull) || errors.Is(err, errDiskFull) {
			return downloadResult{}, err
		}
		if err == nil {
			err = errors.New(locale.Text("unknown_error", lang))
		}
		if ctx.Err() == nil {
			log.Printf("Ошибка загрузки трека из списка source=%s: %v", sourceHost(candidate.URL), err)
			a.checkDownloadCookieFailure(err.Error(), sourceHost(candidate.URL))
		}
		failed.Error = line + ": " + err.Error()
		return failed, nil
	}
	// A single video yields one result; its session is shared with nothing else.
	result := results[0]
	if result.URL == "" {
		// A lighter-format retry re-downloads the matched video itself.
		result.URL = candidate.URL
	}
	if result.Error != "" && !result.TooLarge {
		a.checkDownloadCookieFailure(result.Error, sourceHost(candidate.URL))
		result.Error = line + ": " + result.Error
	}
	return result, nil
}

var (
	tracklistNumbering  = regexp.MustCompile(`^\d{1,4}[.)]\s+`)
	tracklistSeparators = []string{" - ", " – ", " — "}
)

// pastedTracklist reads a message of "Artist - Title" lines, as /export and other tracklist
// exporters write them, optionally numbered. Text that does not look like such a list returns
// nil and is searched as one query: at least two lines, most of them with a dash.
func pastedTracklist(text string) []exportTrack {
	var tracks []exportTrack
	dashed := 0
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(tracklistNumbering.ReplaceAllString(strings.TrimSpace(line), ""))
		if line == "" {
			continue
		}
		track := exportTrack{Title: line}
		cut := -1
		separator := ""
		for _, candidate := range tracklistSeparators {
			if index := strings.Index(line, candidate); index >= 0 && (cut < 0 || index < cut) {
				cut, separator = index, candidate
			}
		}
		if cut >= 0 {
			if artist, title := strings.TrimSpace(line[:cut]), strings.TrimSpace(line[cut+len(separator):]); artist != "" && title != "" {
				track = exportTrack{Artist: artist, Title: title}
				dashed++
			}
		}
		tracks = append(tracks, track)
	}
	if len(tracks) < 2 || dashed < 2 || dashed*2 < len(tracks) {
		return nil
	}
	return tracks[:min(len(tracks), maxExportTracks)]
}

// presentPastedTracklist offers the ranges of a pasted tracklist; each selected track is then
// searched on YouTube and downloaded like a playlist track.
func (a *app) presentPastedTracklist(message *tgbotapi.Message, tracks []exportTrack, lang string) {
	chatID := message.Chat.ID
	preview := mediaPreview{Title: locale.Text("pasted_tracklist_title", lang), TrackCount: len(tracks), IsPlaylist: true, Tracks: tracks, Extractor: tracklistExtractor}
	key, err := a.storeURL(pendingURL{ChatID: chatID, UserID: message.From.ID, Preview: preview, operation: a.currentTiming(message.From.ID).begin("playlist", "tracklist")})
	if err != nil {
		log.Printf("save pending URL: %v", err)
		a.sendText(chatID, locale.Text("download_error", lang, "error", locale.Text("internal_id_error", lang)), "HTML", nil)
		return
	}
	text := strings.Join([]string{
		"📝 <b>" + html.EscapeString(preview.Title) + "</b>",
		locale.Text("preview_tracks", lang, "count", strconv.Itoa(len(tracks))),
		"",
		locale.Text("pasted_tracklist", lang),
		locale.Text("choose_range", lang),
	}, "\n")
	markup := rangePageKeyboard(key, len(tracks), a.cfg.MaxPlaylistTracks, 1, lang, false)
	a.showChoiceKeyboard(chatID, nil, text, markup, key)
}
