package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"musicbot/src/internal/locale"
)

type preparedTrack struct {
	results []downloadResult
	release func()
	err     error
}

// Each elected source writer reserves its own space. Joining its flight or
// repeating an alias doesn't spend another grant. Results stay in input order.
func (a *app) downloadConcurrent(ctx context.Context, items []pendingURL, format, quality string, queued func(int)) ([]downloadResult, error) {
	if len(items) == 0 {
		return nil, nil
	}
	unique := make([]pendingURL, 0, len(items))
	positions := make([]int, len(items))
	keys := make(map[string]int)
	for i, item := range items {
		key := downloadIdentity(item.URL, format, quality)
		position, ok := keys[key]
		if !ok {
			position = len(unique)
			keys[key] = position
			unique = append(unique, item)
		}
		positions[i] = position
	}
	prepared := make([]preparedTrack, len(unique))
	jobs := make(chan int, len(unique))
	for i := range unique {
		jobs <- i
	}
	close(jobs)
	var admission trackAdmission
	var advance func()
	if items[0].Delivery == "zip" {
		advance = statusReporterFromContext(ctx).albumProgress(len(unique))
	}
	run := func(i int) {
		prepared[i] = a.prepareBatchSource(ctx, unique[i], format, quality, &admission, queued)
		if advance != nil && prepared[i].err == nil {
			advance()
		}
	}
	var workers sync.WaitGroup
	for range min(a.cfg.BatchDownloadWorkers, a.cfg.DownloadWorkers, len(unique)) {
		workers.Go(func() {
			for i := range jobs {
				run(i)
			}
		})
	}
	workers.Wait()
	failure := ctx.Err()
	if failure == nil {
		failure = admission.err
	}
	if failure != nil {
		for _, track := range prepared {
			a.downloader.clearSessions(track.results)
		}
		return nil, failure
	}
	var diskErr error
	results := make([]downloadResult, 0, len(items))
	for i, position := range positions {
		track := prepared[position]
		if errors.Is(track.err, errDiskFull) {
			diskErr = track.err
			a.downloader.clearSessions(track.results)
			results = append(results, downloadResult{diskFull: true})
			continue
		}
		if track.err != nil || len(track.results) == 0 {
			a.downloader.clearSessions(track.results)
			reason := locale.Text("unknown_error", locale.Default)
			if track.err != nil {
				reason = track.err.Error()
			}
			results = append(results, downloadResult{Title: items[i].Preview.Title, Artist: items[i].Preview.Artist, URL: items[i].URL, Error: reason})
			continue
		}
		for _, result := range track.results {
			if result.URL == "" {
				result.URL = items[i].URL
			}
			results = append(results, result)
		}
	}
	return results, diskErr
}

func (a *app) prepareBatchSource(ctx context.Context, item pendingURL, format, quality string, admission *trackAdmission, queued func(int)) preparedTrack {
	if result, oversized := a.downloader.oversizedPreview(item, format, quality); oversized {
		return preparedTrack{results: []downloadResult{result}}
	}
	results, err := a.prepareCollectionSource(ctx, item, format, quality, admission, queued)
	return preparedTrack{results: results, err: err}
}

// Local copies and remote transfers both use one admission per collection.
// A cache miss must not compete with another member for a second initial slot.
func (a *app) prepareCollectionSource(ctx context.Context, item pendingURL, format, quality string, admission *trackAdmission, queued func(int)) ([]downloadResult, error) {
	return a.prepareSource(ctx, item, format, quality, func(ctx context.Context) ([]downloadResult, error) {
		slot, err := admission.acquire(ctx, a, queued, item.URL, format, quality)
		if err != nil {
			return nil, err
		}
		defer slot()
		if a.useLocalZIP(item) {
			started := time.Now()
			local, ok, err := a.localZIPMember(ctx, item, format, quality)
			if err != nil {
				return nil, err
			}
			if ok {
				logMediaStageContext(ctx, "zip_local_copy", "telegram", started, local.Size, true, "mode", "zip")
				return []downloadResult{local}, nil
			}
		}
		return a.downloader.downloadRangeWithPreview(withDiskBudget(ctx, a.disk), item.URL, format, quality, 0, 0, item.Preview, nil)
	})
}
