package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// probeJSONTTL bounds how long a probe dump may back a download; the format URLs
// inside can carry expiring CDN signatures, so older hits are ignored.
const probeJSONTTL = 5 * time.Minute

// probeJSONCache remembers the full dump of a single-track probe so the download
// can start from --load-info instead of a second network resolve.
type probeJSONCache struct {
	mu      sync.Mutex
	entries map[string]probeJSONEntry
}

type probeJSONEntry struct {
	raw      []byte
	at       time.Time
	fallback bool
}

// probeCacheSize caps the cache; entries rarely exceed a few hundred kilobytes.
const probeCacheSize = 64

func newProbeJSONCache() *probeJSONCache {
	return &probeJSONCache{entries: make(map[string]probeJSONEntry, probeCacheSize)}
}

func (c *probeJSONCache) store(url string, raw []byte, fallback bool) {
	url = strings.TrimSpace(url)
	if c == nil || url == "" || len(raw) == 0 || len(raw) > 4<<20 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, refreshing := c.entries[url]; !refreshing && len(c.entries) >= probeCacheSize {
		var oldestKey string
		oldest := time.Now().Add(time.Hour)
		for key, entry := range c.entries {
			if entry.at.Before(oldest) {
				oldest, oldestKey = entry.at, key
			}
		}
		if oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[url] = probeJSONEntry{raw: raw, at: time.Now(), fallback: fallback}
}

// get returns a fresh dump of the track, or nil when it is absent or expired.
func (c *probeJSONCache) get(url string) []byte { return c.getEntry(url).raw }

func (c *probeJSONCache) getEntry(url string) probeJSONEntry {
	if c == nil {
		return probeJSONEntry{}
	}
	key := strings.TrimSpace(url)
	if key == "" {
		return probeJSONEntry{}
	}
	c.mu.Lock()
	entry, ok := c.entries[key]
	if ok && time.Since(entry.at) > probeJSONTTL {
		delete(c.entries, key)
		ok = false
	}
	c.mu.Unlock()
	if !ok {
		return probeJSONEntry{}
	}
	return entry
}

// freshProbeJSON returns the cached dump of a single track for the download fast path.
func (d *downloader) freshProbeJSON(url string) []byte {
	return d.probeCache.get(url)
}

// maybeCacheProbeJSON stores the dump of a single-video probe. Flat-playlist listings
// and search dumps stay untracked: only a self-contained video dump can feed --load-info.
func (d *downloader) maybeCacheProbeJSON(url string, info *mediaInfo, raw []byte, fallback bool) {
	if info == nil || info.Type == "playlist" || len(info.Entries) > 0 {
		return
	}
	// runDownload never uses a cached dump for YouTube. Keep space for
	// providers that do reuse it, and avoid retaining signed YouTube URLs.
	if info.ID == "" || argsHaveYouTubeTarget([]string{"--", url}) {
		return
	}
	d.probeCache.store(url, bytes.TrimSpace(raw), fallback)
}

// runProbeJSONDownload reuses the probe dump: yt-dlp resolves nothing, downloads the
// picked format straight from the URLs the dump already carries. Any error falls back
// to the normal download path in the caller.
type vkCachedURLKey struct{}
type vkCachedRoute struct {
	rawURL string
	guard  bool
}

var errVKSlowTransfer = errors.New("VK Music CDN transfer too slow on the direct route")

func (d *downloader) runProbeJSONDownload(ctx context.Context, raw []byte, url string, argsFor func(items []int, progressFile string) []string, sessionDir, manifest string, selected []int, playlist bool, progress downloadProgress, total int) (string, error) {
	if playlist || len(selected) > 1 {
		return "", errors.New("probe json has sense only for single tracks")
	}
	path := filepath.Join(sessionDir, "probe-info.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(path) }()
	// Hold the VK gate for VK singles even though the args carry no URL anymore.
	release, err := d.acquireVKMusic(ctx, []string{"--", url})
	if err != nil {
		return "", err
	}
	defer release()
	progressFile := filepath.Join(sessionDir, "progress.log")
	args := argsFor(selected, progressFile)
	tail := len(args) - 2
	if tail < 0 || args[tail] != "--" || args[tail+1] != url {
		return "", errors.New("probe json download: unexpected args tail")
	}
	args = args[:tail]
	if vk, ok := parseVKMusicURL(url); ok && !vk.Playlist {
		run := func(proxy string, guard bool) (string, error) {
			routeCtx := context.WithValue(ctx, vkCachedURLKey{}, vkCachedRoute{url, guard})
			opts := append(append([]string(nil), args...), "--proxy", proxy, "--socket-timeout", "8", "--retries", "0",
				"--concurrent-fragments", "1", "--fragment-retries", "1", "--abort-on-unavailable-fragments", "--load-info", path)
			_, stderr, err := d.runWithProgressOnce(routeCtx, opts, progressFile, progress, total)
			return stderr, err
		}
		stderr, err := run("", d.vkProxy != nil)
		if (err == nil && probeJSONDownloaded(manifest)) || d.vkProxy == nil || ctx.Err() != nil {
			return stderr, err
		}
		for _, partial := range regularFilePaths(sessionDir) {
			if partial != path {
				_ = os.Remove(partial)
			}
		}
		_ = os.Remove(manifest)
		logMediaStageContext(ctx, "vk_cdn_fallback", sourceHost(url), time.Now(), 0, true)
		// Reuse a still-valid URL once, now through the configured Moscow route.
		// If neither route can read it, the caller refreshes it with VK cookies.
		return run(d.vkProxy.String(), false)
	}
	if route, ok := ctx.Value(yandexDownloadRouteKey{}).(yandexDownloadRoute); ok {
		cookies, cleanup, err := d.yandexMusicCookies()
		if err != nil {
			return "", err
		}
		defer cleanup()
		args = append(args, "--proxy", route.proxy, "--cookies", cookies, "--socket-timeout", "12", "--retries", "0")
	}
	args = append(args, "--load-info", path)
	_, stderr, err := d.runWithProgressOnce(ctx, args, progressFile, progress, total)
	return stderr, err
}

// probeJSONDownloaded reports whether the fast pass actually produced a track.
func probeJSONDownloaded(manifest string) bool {
	downloaded, err := readManifest(manifest)
	return err == nil && len(downloaded) > 0
}

// regularFilePaths lists the regular files of a session directory for cleanup.
func regularFilePaths(root string) []string {
	var paths []string
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		paths = append(paths, path)
		return nil
	})
	return paths
}
