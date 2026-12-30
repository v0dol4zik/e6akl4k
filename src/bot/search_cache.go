package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"time"

	"musicbot/src/internal/queue"
)

const (
	searchCacheTTL  = 5 * time.Minute
	searchCacheSize = 512
)

// Only the public fields of flat YouTube search results may be shared. In
// particular, an inlineCandidate can hold a user, selection map and trace.
type searchVideo struct {
	id, title, artist, duration string
}

type searchPage struct {
	videos  []searchVideo
	dropped int // retry count, not the original or shortened query
}

func (p searchPage) ranked(query string, expectedDuration int) []inlineCandidate {
	for range p.dropped {
		query, _ = dropLastSearchWord(query)
	}
	// rankCandidates edits scores and sorts in place. Never rank shared data.
	out := make([]inlineCandidate, len(p.videos))
	for i, video := range p.videos {
		out[i] = youtubeCandidate(video.id)
		out[i].Title, out[i].Artist, out[i].Duration = video.title, video.artist, video.duration
	}
	return rankCandidates(query, expectedDuration, out)
}

type cachedSearch struct {
	page    searchPage
	expires time.Time
}

// Count yt-dlp launches inside the shared search, including retries without
// cookies. A cache hit reuses the candidates, never the original attempt count.
type searchAttemptsKey struct{}

type searchResult struct {
	page     searchPage
	attempts int64
	profile  *youtubeProfile
	admitted time.Time // zero for a cache hit or a rejected lookup
	cached   bool
}

type searchCache struct {
	flights sharedFlights[searchResult]
	mu      sync.Mutex
	entries map[string]cachedSearch
}

// Keep punctuation and version qualifiers significant. Do not retain free text
// (including lyrics and forwarded metadata) as a key or emit it in metrics.
func searchKey(query string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.Join(strings.Fields(query), " "))))
	return string(sum[:])
}

func (c *searchCache) get(key string) (searchPage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if ok && !time.Now().Before(entry.expires) {
		delete(c.entries, key)
		return searchPage{}, false
	}
	return entry.page, ok
}

func (c *searchCache) put(key string, page searchPage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]cachedSearch)
	}
	if len(c.entries) >= searchCacheSize {
		var oldest string
		for k, entry := range c.entries {
			if oldest == "" || entry.expires.Before(c.entries[oldest].expires) {
				oldest = k
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = cachedSearch{page: page, expires: time.Now().Add(searchCacheTTL)}
}

// Join before admission: duplicates take neither a worker nor a queue entry.
// A short inline deadline must not abort a chat or tracklist caller's search.
func (a *app) runRankedLookup(ctx context.Context, query string, expectedDuration int) ([]inlineCandidate, error) {
	started := time.Now()
	key := searchKey(query)
	result, err := a.searches.flights.doContext(ctx, key, func(work context.Context) (searchResult, error) {
		if page, ok := a.searches.get(key); ok {
			return searchResult{page: page, cached: true}, nil
		}
		// Bound the lifetime of a job even if new waiters keep arriving.
		work, cancel := context.WithTimeout(work, tracklistSearchTimeout)
		defer cancel()
		_, release, err := a.lookups.Acquire(work)
		if err != nil {
			return searchResult{}, err
		}
		defer release()
		r := searchResult{admitted: time.Now()}
		work = context.WithValue(work, searchAttemptsKey{}, &r)
		r.page, err = a.downloader.searchYouTubePage(work, query)
		if work.Err() != nil {
			return r, work.Err()
		}
		if err == nil {
			a.searches.put(key, r.page)
		}
		return r, err
	})
	if op := mediaOperationFromContext(ctx); op != nil {
		op.searchAttempts.Add(result.attempts)
		// A late joiner saw only part of the shared process. A retry or cache
		// hit likewise has no single HTTP profile matching its lookup timer.
		if err == nil && result.attempts == 1 && !result.admitted.Before(started) {
			op.searchProfile.Store(result.profile)
		}
	}
	if !result.cached {
		if result.admitted.IsZero() {
			logMediaStageContext(ctx, "lookup_queue", "youtube", started, 0, false)
			if errors.Is(err, queue.ErrFull) && a.store != nil {
				a.store.increment(a.ctx, "queue_rejected")
			}
			return nil, err
		}
		// Count only the part of the shared queue wait this caller saw.
		wait := max(0, result.admitted.Sub(started))
		logMediaElapsed(ctx, "lookup_queue", "youtube", wait, 0, true)
		started = started.Add(wait)
	}
	if err != nil {
		logMediaStageContext(ctx, "search_lookup", "youtube", started, 0, false)
		return nil, err
	}
	candidates := result.page.ranked(query, expectedDuration)
	if result.cached {
		// cache_hit denotes a delivered audio file, not just cached search results.
		logMediaStageContext(ctx, "search_lookup", "youtube", started, 0, true, "mode", "search_cache")
	} else {
		logMediaStageContext(ctx, "search_lookup", "youtube", started, 0, true)
	}
	return candidates, nil
}

// Relax only an empty result, never a transient provider failure. Preserve
// which attempt succeeded so repeat searches skip even the unsuccessful calls.
func (d *downloader) searchYouTubePage(ctx context.Context, query string) (searchPage, error) {
	for dropped := 0; ; dropped++ {
		videos, err := d.youtubeSearch(ctx, query)
		if err == nil {
			return searchPage{videos: videos, dropped: dropped}, nil
		}
		if dropped >= searchRelaxRetries || !errors.Is(err, errNothingFound) {
			return searchPage{}, err
		}
		shorter, ok := dropLastSearchWord(query)
		if !ok {
			return searchPage{}, err
		}
		query = shorter
	}
}
