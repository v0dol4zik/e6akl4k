package main

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"
)

// A watch URL that also selects a playlist must retain playlist semantics.
func singleYouTubeID(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User != nil || parsed.Host != parsed.Hostname() || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Query().Get("list") != "" {
		return ""
	}
	id, playlist := youtubeLinkTarget(rawURL)
	if playlist {
		return ""
	}
	return id
}

func downloadIdentity(rawURL, format, quality string) string {
	if id := singleYouTubeID(rawURL); id != "" {
		return sourceCacheKey("youtube", id, format, quality)
	}
	return generalCacheKey(rawURL, format, quality)
}

// No stream URLs or cookies cross process boundaries on this path. yt-dlp
// obtains metadata and applies the duration/live filter before downloading.
func (a *app) directYouTubePreview(rawURL, format, quality string) (mediaPreview, bool) {
	id := singleYouTubeID(rawURL)
	if !a.cfg.YouTubeSingleExtract || id == "" || !validDownloadOption(format, quality) {
		return mediaPreview{}, false
	}
	return mediaPreview{URL: rawURL, Title: "YouTube", TrackCount: 1, SourceID: id, Extractor: "youtube", direct: true}, true
}

func (a *app) cachedYouTubePreview(ctx context.Context, rawURL, format, quality string) (mediaPreview, bool) {
	id := singleYouTubeID(rawURL)
	if id == "" || a.store == nil {
		return mediaPreview{}, false
	}
	options := [][2]string{{format, quality}}
	if !validDownloadOption(format, quality) {
		options = [][2]string{{"mp3", "best"}, {"mp3", "320"}, {"mp3", "128"}, {"m4a", "best"}, {"flac", "best"}, {"ogg", "best"}}
	}
	for _, option := range options {
		entry, ok := a.store.cachedAudio(ctx, sourceCacheKey("youtube", id, option[0], option[1]), a.cfg.CacheTTL)
		if !ok {
			continue
		}
		return mediaPreview{URL: rawURL, Title: entry.Title, Artist: entry.Artist, Duration: entry.Duration, DurationSeconds: inlineDurationSeconds(entry.Duration), TrackCount: 1, SourceID: id, Extractor: "youtube", Thumbnail: youtubeThumbnail(id)}, true
	}
	return mediaPreview{}, false
}

type batchInspection struct {
	preview mediaPreview
	err     error
}

// Naming a single video does not require extracting its playable formats. Keep
// that work for the download, which also checks duration/live status and size.
func (a *app) fastYouTubePreview(ctx context.Context, rawURL string) (mediaPreview, bool) {
	if !a.cfg.YouTubeSingleExtract || singleYouTubeID(rawURL) == "" || ctx.Err() != nil {
		return mediaPreview{}, false
	}
	previewCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	started := time.Now()
	preview, err := youtubeOEmbedPreview(previewCtx, rawURL)
	logMediaStageContext(ctx, "source_preview_metadata", "youtube", started, 0, err == nil)
	return preview, err == nil
}

func youtubeOEmbedPreview(ctx context.Context, rawURL string) (mediaPreview, error) {
	id := singleYouTubeID(rawURL)
	if id == "" {
		return mediaPreview{}, errors.New("not a single YouTube video")
	}
	canonical := "https://www.youtube.com/watch?v=" + id
	title, artist, err := fetchOEmbed(ctx, "https://www.youtube.com/oembed?format=json&url="+url.QueryEscape(canonical))
	if err != nil {
		return mediaPreview{}, err
	}
	return mediaPreview{URL: rawURL, Title: title, Artist: artist, SourceID: id, Extractor: "youtube", Thumbnail: youtubeThumbnail(id), TrackCount: 1, direct: true}, nil
}

// A timed-out full probe can still offer the format keyboard. oEmbed has no
// duration; the direct download path checks duration/live status before transfer.
func (a *app) youtubePreviewAfterTimeout(ctx context.Context, rawURL string, probeErr error) (mediaPreview, error) {
	id := singleYouTubeID(rawURL)
	if !a.cfg.YouTubeSingleExtract || id == "" || ctx.Err() != nil || !errors.Is(probeErr, context.DeadlineExceeded) {
		return mediaPreview{}, probeErr
	}
	fallbackCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	started := time.Now()
	preview, err := youtubeOEmbedPreview(fallbackCtx, rawURL)
	logMediaStageContext(ctx, "source_preview_fallback", "youtube", started, 0, err == nil)
	if err != nil {
		return mediaPreview{}, probeErr
	}
	return preview, nil
}

func (a *app) inspectBatchLinks(ctx context.Context, urls []string, format, quality string) []batchInspection {
	results := make([]batchInspection, len(urls))
	jobs := make(chan int, len(urls))
	for i := range urls {
		jobs <- i
	}
	close(jobs)
	var workers sync.WaitGroup
	for range min(2, len(urls)) {
		workers.Go(func() {
			for i := range jobs {
				rawURL := urls[i]
				if requiresMusicResolution(rawURL) {
					continue
				}
				if preview, ok := a.cachedYouTubePreview(ctx, rawURL, format, quality); ok {
					results[i].preview = preview
					continue
				}
				if preview, ok := a.directYouTubePreview(rawURL, format, quality); ok {
					results[i].preview = preview
					continue
				}
				func() {
					linkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
					defer cancel()
					started := time.Now()
					_, release, err := a.lookups.Acquire(linkCtx)
					logMediaStageContext(ctx, "lookup_queue", sourceHost(rawURL), started, 0, err == nil)
					if err != nil {
						results[i].err = err
						return
					}
					defer release()
					if quick, ok := a.fastYouTubePreview(linkCtx, rawURL); ok {
						results[i].preview = quick
						return
					}
					results[i].preview, results[i].err = a.inspectURL(linkCtx, rawURL)
					if results[i].err != nil {
						results[i].preview, results[i].err = a.youtubePreviewAfterTimeout(ctx, rawURL, results[i].err)
					}
				}()
			}
		})
	}
	workers.Wait()
	return results
}

func youtubeSourceName(rawURL string) string {
	if singleYouTubeID(rawURL) != "" {
		return "youtube"
	}
	return strings.ToLower(sourceHost(rawURL))
}

func (a *app) cachedResult(ctx context.Context, item pendingURL, format, quality string) (downloadResult, bool) {
	if a.store == nil {
		return downloadResult{}, false
	}
	keys := []string{}
	for _, key := range []string{downloadIdentity(item.URL, format, quality), sourceCacheKey(item.Preview.Extractor, item.Preview.SourceID, format, quality), generalCacheKey(item.URL, format, quality)} {
		if key != "" {
			keys = append(keys, key)
		}
	}
	// Fingerprint candidates follow the exact keys: the same song reached through a
	// different link still plays from cache when artist, title and duration agree.
	fingerprintKeys := map[string]bool{}
	seen := map[string]bool{}
	for _, key := range keys {
		seen[key] = true
	}
	for _, candidate := range a.store.audioFingerprintKeys(ctx, item.Preview.Artist, item.Preview.Title, format, quality) {
		if candidate.CacheKey == "" || seen[candidate.CacheKey] {
			continue
		}
		seen[candidate.CacheKey] = true
		keys = append(keys, candidate.CacheKey)
		fingerprintKeys[candidate.CacheKey] = true
	}
	for _, key := range keys {
		if entry, ok := a.store.cachedAudio(ctx, key, a.cfg.CacheTTL); ok && entry.Size <= a.fileLimit() {
			if fingerprintKeys[key] {
				// Check the cut and encoding before serving a fingerprint hit.
				if !fingerprintMatches(entry, item.Preview, format, quality) {
					continue
				}
				a.store.increment(ctx, "fingerprint_cache_hits")
			}
			return downloadResult{Cached: &entry, CacheKey: key, Quality: quality, URL: item.URL, Title: entry.Title, Artist: entry.Artist, Duration: entry.Duration, DurationSeconds: inlineDurationSeconds(entry.Duration), Size: entry.Size}, true
		}
	}
	return downloadResult{}, false
}
