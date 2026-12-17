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
func (a *app) downloadConcurrent(ctx context.Context, items []pendingURL, format, quality string, queued func(int), progress downloadProgress) ([]downloadResult, error) {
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
	run := func(i int) {
		item := unique[i]
		if result, oversized := a.downloader.oversizedPreview(item, format, quality); oversized {
			prepared[i].results = []downloadResult{result}
			return
		}
		prepared[i].results, prepared[i].err = a.prepareSource(ctx, item, format, quality, func(ctx context.Context) ([]downloadResult, error) {
			slot, err := admission.acquire(ctx, a, queued, format, quality)
			if err != nil {
				return nil, err
			}
			defer slot()
			return a.downloader.downloadRangeWithPreview(withDiskBudget(ctx, a.disk), item.URL, format, quality, 0, 0, item.Preview, nil)
		})
	}
	// Count positions for this recipient after prepareSource returns. A shared
	// download can serve several requests and several positions in each one.
	var finished chan int
	if progress != nil {
		finished = make(chan int, len(unique))
	}
	var workers sync.WaitGroup
	for range min(a.cfg.BatchDownloadWorkers, a.cfg.DownloadWorkers, len(unique)) {
		workers.Go(func() {
			for i := range jobs {
				run(i)
				if finished != nil {
					finished <- i
				}
			}
		})
	}
	if finished != nil {
		reportPreparedTracks(ctx, finished, positions, len(unique), progress)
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

func reportPreparedTracks(ctx context.Context, finished <-chan int, positions []int, unique int, progress downloadProgress) {
	weight := make([]int, unique)
	for _, i := range positions {
		weight[i]++
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	completed, reported := 0, 0
	for completed < len(positions) {
		select {
		case <-ctx.Done():
			return
		case i := <-finished:
			completed += weight[i]
		case <-ticker.C:
			if completed > reported && ctx.Err() == nil {
				progress(completed, len(positions))
				reported = completed
				// Wait out the edit throttle before reporting another position.
				// A stalled download may have no further completions.
				ticker.Reset(time.Second)
			}
		}
	}
}
