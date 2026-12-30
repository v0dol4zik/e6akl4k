package main

import (
	"context"
	"errors"
	"time"
)

// Mixed cached/local playlist results are sent in source order. A rejected
// Telegram file_id is invalidated and downloaded once through the normal gate.
func (a *app) sendCachedResults(chatID int64, results []downloadResult, format, lang string, summary bool, reporters ...*statusReporter) (deliveryReport, error) {
	defer a.downloader.clearSessions(results)
	var reporter *statusReporter
	if len(reporters) > 0 {
		reporter = reporters[0]
	}
	ctx := reporterContext(reporter)
	report := deliveryReport{}
	var diskErr error
	for i, result := range results {
		// The outer call retains the original sessions until every item is sent.
		result.Session = ""
		if ctx.Err() != nil {
			report.Interrupted = true
			report.Failed += len(results) - i
			break
		}
		if result.diskFull {
			report.Failed++
			continue
		}
		if result.Position == 0 {
			result.Position, result.Total = i+1, len(results)
		}
		if receiptFrom(ctx).sent(result.Position) {
			report.Delivered++
			continue
		}
		if result.Cached != nil {
			started := time.Now()
			confirmed, err := a.sendCachedAudio(ctx, chatID, *result.Cached, lang, result)
			logMediaStageContext(ctx, "telegram_file_id_send", "telegram", started, 0, err == nil, "format", format, "quality", result.Quality, "cache_hit", true)
			if err == nil {
				a.confirmMedia(receiptFrom(ctx), confirmed, true, result.Position)
				mediaOperationFromContext(ctx).delivered(ctx)
				a.store.increment(a.ctx, "cache_hits")
				report.Delivered++
				continue
			}
			if ctx.Err() != nil {
				report.Interrupted = true
				report.Failed += len(results) - i
				break
			}
			if invalidCachedFileError(err) {
				a.store.deleteCachedAudio(ctx, result.CacheKey)
				preview, _ := a.directYouTubePreview(result.URL, format, result.Quality)
				fresh, downloadErr := a.runDownloadRangeQueuedWithPreview(ctx, result.URL, format, result.Quality, 0, 0, preview, nil, nil)
				if downloadErr == nil && len(fresh) == 1 {
					fresh[0].Position, fresh[0].Total = result.Position, result.Total
					sent, err := a.sendResultsIndividuallyWithSummary(chatID, fresh, format, lang, false, reporters...)
					report.add(sent)
					if err != nil {
						return report, err
					}
					continue
				}
				a.downloader.clearSessions(fresh)
				if errors.Is(downloadErr, errDiskFull) {
					report.Failed++
					diskErr = downloadErr
					continue
				}
				if downloadErr != nil {
					err = downloadErr
				}
			}
			result.Cached, result.Error = nil, err.Error()
		}
		sent, err := a.sendResultsIndividuallyWithSummary(chatID, []downloadResult{result}, format, lang, false, reporters...)
		report.add(sent)
		if err != nil {
			return report, err
		}
	}
	if summary && diskErr == nil && !report.Interrupted {
		a.sendPlaylistSummary(chatID, report, lang)
	}
	return report, diskErr
}

// Never return a bare file_id for ZIP, including size prechecks. Only a
// preparation worker may try to materialize a local copy.
func (a *app) cachedPlaylistResult(ctx context.Context, pending pendingURL, item pendingURL, format, quality string) (downloadResult, bool) {
	if pending.Delivery == "zip" {
		return downloadResult{}, false
	}
	return a.cachedResult(ctx, item, format, quality)
}
