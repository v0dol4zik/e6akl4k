package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type yandexDownloadRouteKey struct{}
type yandexDownloadRoute struct {
	source, proxy string
	guard         bool
}

var errYandexSlowTransfer = errors.New("Яндекс Музыка: передача слишком медленная")
var errYandexEmptyDownload = errors.New("Яндекс Музыка не вернула аудиофайл")

func yandexProxyString(proxy *url.URL) string {
	if proxy == nil {
		return ""
	}
	return proxy.String()
}

func yandexShouldSwitch(ctx context.Context, stderr string, err error) bool {
	if ctx.Err() != nil || err == nil || errors.Is(err, errDiskFull) || diskSpaceError(err) {
		return false
	}
	return errors.Is(err, errYandexSlowTransfer) || errors.Is(err, context.DeadlineExceeded) ||
		yandexTransientMessage(stderr) || strings.Contains(stderr, "HTTP Error 451") ||
		strings.Contains(strings.ToLower(stderr), "connection refused") ||
		strings.Contains(strings.ToLower(stderr), "network is unreachable")
}

func (d *downloader) yandexSingleRoutes(rawURL string) (primary, alternate string) {
	if yandexSingleTrackID(rawURL) == "" {
		return "", ""
	}
	primary, alternate = yandexProxyString(d.yandexProxyFor(rawURL)), yandexProxyString(d.yandexFallbackProxy)
	if alternate == primary {
		alternate = ""
	}
	return primary, alternate
}

func withYandexRoute(ctx context.Context, rawURL, proxy string, guard bool) context.Context {
	return context.WithValue(ctx, yandexDownloadRouteKey{}, yandexDownloadRoute{sourceHost(rawURL), proxy, guard})
}

func yandexRouteArgs(ctx context.Context, args []string) ([]string, bool) {
	if route, ok := ctx.Value(yandexDownloadRouteKey{}).(yandexDownloadRoute); ok && yandexMusicArgsTarget(args) {
		return argsBeforeSeparator(args, "--proxy", route.proxy, "--socket-timeout", "12", "--retries", "0", "--extractor-retries", "0"), true
	}
	return args, false
}

func (d *downloader) runYandexSingleDownload(ctx context.Context, started time.Time, rawURL, format, quality, sessionDir, manifest string, selected []int, progress downloadProgress, total int, argsFor func([]int, string) []string) (stderr string, err error) {
	primary, alternate := d.yandexSingleRoutes(rawURL)
	hasAlternate := alternate != ""
	cached := d.probeCache.getEntry(rawURL)
	first, next := primary, alternate
	firstLabel, nextLabel := "primary", "fallback"
	if cached.fallback && hasAlternate {
		// Signed CDN URLs must be requested via the same exit as their probe.
		first, next = alternate, primary
		firstLabel, nextLabel = nextLabel, firstLabel
	}
	routeLabel := firstLabel
	defer func() {
		logMediaStageContext(ctx, "source_download", sourceHost(rawURL), started, regularFilesSize(sessionDir), err == nil, "format", format, "quality", quality, "route", routeLabel)
	}()
	routed := func(proxy string, guard bool) context.Context {
		return withYandexRoute(ctx, rawURL, proxy, guard)
	}
	reset := func() {
		for _, path := range regularFilePaths(sessionDir) {
			_ = os.Remove(path)
		}
		_ = os.Remove(manifest)
	}
	fresh := func(proxy string, guard bool) (string, error) {
		progressFile := filepath.Join(sessionDir, "progress.log")
		_, msg, failure := d.runWithProgress(routed(proxy, guard), argsFor(selected, progressFile), progressFile, progress, total)
		if failure == nil && !probeJSONDownloaded(manifest) {
			failure = errYandexEmptyDownload
		}
		return msg, failure
	}
	fallback := func() (string, error) {
		reset()
		routeLabel = nextLabel
		logMediaStageContext(ctx, "yandex_route_fallback", sourceHost(rawURL), time.Now(), 0, true)
		// Re-extract on this route: the cached CDN URL may be bound to the first exit.
		return fresh(next, false)
	}
	if raw := cached.raw; len(raw) > 0 {
		stderr, err = d.runProbeJSONDownload(routed(first, hasAlternate), raw, rawURL, argsFor, sessionDir, manifest, selected, false, progress, total)
		if err == nil && probeJSONDownloaded(manifest) {
			routeLabel = firstLabel + "_cache"
			return
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, errDiskFull) || diskSpaceError(err) {
			return "", errDiskFull
		}
		if hasAlternate && yandexShouldSwitch(ctx, stderr, err) {
			return fallback()
		}
		reset()
	}
	stderr, err = fresh(first, hasAlternate)
	if hasAlternate && yandexShouldSwitch(ctx, stderr, err) {
		return fallback()
	}
	return
}
