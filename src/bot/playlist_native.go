package main

import (
	"context"
	"sync"
)

// The first part still obtains a fresh flat listing after selection. Only
// this request can reuse it. Each range gets its own fresh download manifest.
// Only the sequential producer populates info. Parallel ranges only read it.
type playlistListing struct {
	info *mediaInfo
}

func (l *playlistListing) probe(ctx context.Context, d *downloader, rawURL string) (*mediaInfo, string, error) {
	if l == nil {
		return d.probe(ctx, rawURL, "--flat-playlist")
	}
	if l.info != nil {
		return l.info, "", nil
	}
	info, stderr, err := d.probe(ctx, rawURL, "--flat-playlist")
	if err == nil && len(info.Entries) > 0 && len(info.Entries) <= maxExportTracks {
		// Retain only the fields used for selection, size checks and matching.
		entries := make([]*mediaInfo, len(info.Entries))
		for i, e := range info.Entries {
			if e == nil {
				continue
			}
			entries[i] = &mediaInfo{
				ID: e.ID, Title: e.Title, Track: e.Track, Artist: e.Artist, Uploader: e.Uploader, Channel: e.Channel,
				Duration: e.Duration, DurationString: e.DurationString, Extractor: e.Extractor,
				ExtractorKey: e.ExtractorKey, IEKey: e.IEKey, WebpageURL: e.pageURL(),
			}
		}
		l.info = &mediaInfo{Type: "playlist", Entries: entries}
	}
	return info, stderr, err
}

func (a *app) canSplitNativePart(pending pendingURL, start, end int) bool {
	l := pending.Preview.listing
	if l == nil || l.info == nil || end > len(l.info.Entries) || pending.Delivery != "individual" {
		return false
	}
	// Amortize process startup over at least three tracks per range.
	if end-start+1 < 6 || min(a.cfg.BatchDownloadWorkers, a.cfg.DownloadWorkers) < 2 {
		return false
	}
	_, vk := parseVKMusicURL(pending.URL)
	return !vk
}

// Keep provider-native extraction, retries and verification. Each half takes
// one global slot and a writer grant from the same bounded part reservation.
func (a *app) downloadNativePart(ctx context.Context, pending pendingURL, format, quality string, start, end int, queued func(int)) ([]downloadResult, error) {
	var admission trackAdmission
	mid := (start + end) / 2
	var halves [2]preparedTrack
	var workers sync.WaitGroup
	for i, bounds := range [][2]int{{start, mid}, {mid + 1, end}} {
		workers.Go(func() {
			release, err := admission.acquire(ctx, a, queued, pending.URL, format, quality)
			if err != nil {
				halves[i].err = err
				return
			}
			defer release()
			halves[i].results, halves[i].err = a.downloader.downloadRangeWithPreview(withDiskBudget(ctx, a.disk), pending.URL, format, quality, bounds[0], bounds[1], pending.Preview, nil)
		})
	}
	workers.Wait()
	results := append(halves[0].results, halves[1].results...)
	if err := firstError(ctx.Err(), firstError(halves[0].err, halves[1].err)); err != nil {
		a.downloader.clearSessions(results)
		return nil, err
	}
	return results, nil
}
