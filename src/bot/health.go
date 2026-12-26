package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"musicbot/src/internal/locale"
)

type healthReport struct {
	QuarantinedUpdates int64  `json:"quarantined_updates"`
	UpdateQueue        string `json:"update_queue"`
	Status             string `json:"status"`
	Database           string `json:"database"`
	TelegramPolling    string `json:"telegram_polling,omitempty"`
	YTDLP              string `json:"yt_dlp"`
	YTDLPCookies       string `json:"yt_dlp_cookies"`
	DiskFreeBytes      uint64 `json:"disk_free_bytes"`
	ActiveDownloads    int    `json:"active_downloads"`
	QueuedDownloads    int    `json:"queued_downloads"`
	ActiveLookups      int    `json:"active_lookups"`
	QueuedLookups      int    `json:"queued_lookups"`
	ActiveArchives     int    `json:"active_archives"`
	QueuedArchives     int    `json:"queued_archives"`
}

func (a *app) health(ctx context.Context) (healthReport, bool) {
	return a.checkHealth(ctx, false)
}

// An isolated update requires operator attention, not a container rollback.
func (a *app) checkHealth(ctx context.Context, readiness bool) (healthReport, bool) {
	report := healthReport{UpdateQueue: "ok", Status: "ok", Database: "ok", YTDLP: "ok", YTDLPCookies: "ok"}
	ok := true
	if a.pollStatus != nil {
		report.TelegramPolling = "ok"
		if (a.ctx != nil && a.ctx.Err() != nil) || !a.pollStatus.healthy(time.Now()) {
			report.TelegramPolling = "unavailable"
			ok = false
		}
	}
	if a.store == nil || !a.store.queueWritable(ctx) || (a.pollStatus != nil && (a.pollStatus.persistFailed.Load() || a.pollStatus.finishing.Load() != 0)) {
		report.Database = "error"
		ok = false
	}
	if a.store != nil {
		count, err := a.store.quarantinedUpdates(ctx)
		report.QuarantinedUpdates = count
		if err != nil || a.store.normalReadFailed.Load() || a.store.priorityReadFailed.Load() {
			report.UpdateQueue = "error"
			ok = false
		} else if count > 0 {
			report.UpdateQueue = "quarantined"
			if !readiness {
				ok = false
			}
		}
	}
	if info, err := os.Stat(a.downloader.bin); err != nil || !info.Mode().IsRegular() {
		report.YTDLP = "error"
		ok = false
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(filepath.Clean(a.downloader.downloadDir), &stat); err == nil {
		report.DiskFreeBytes = stat.Bavail * uint64(stat.Bsize)
		// DiskWarningBytes is the warning level and the floor playlist batches wait for; the
		// service is unhealthy only below a quarter of it, as on the status page.
		threshold := a.cfg.DiskWarningBytes / 4
		if threshold <= 0 {
			threshold = 100 * 1024 * 1024
		}
		if report.DiskFreeBytes < uint64(threshold) {
			ok = false
		}
	} else {
		ok = false
	}
	report.YTDLPCookies = a.cookieStatus(ctx)
	report.ActiveDownloads, report.QueuedDownloads, _ = a.downloads.Snapshot()
	report.ActiveLookups, report.QueuedLookups, _ = a.lookups.Snapshot()
	report.ActiveArchives, report.QueuedArchives, _ = a.archives.Snapshot()
	if !ok {
		report.Status = "degraded"
	}
	return report, ok
}

func startHTTPServer(ctx context.Context, a *app, addr string) *http.Server {
	server := &http.Server{Addr: addr, Handler: observabilityHandler(a), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("HTTP observability server: %v", err)
		}
	}()
	return server
}

func observabilityHandler(a *app) http.Handler {
	mux := http.NewServeMux()
	check := func(w http.ResponseWriter, r *http.Request) {
		checkCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		report, ok := a.checkHealth(checkCtx, r.URL.Path == "/readyz")
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(report)
	}
	mux.HandleFunc("GET /healthz", check)
	mux.HandleFunc("GET /readyz", check)
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		snapshot, err := a.metrics.get(r.Context(), a.store)
		if err != nil {
			http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		quarantined, err := a.store.quarantinedUpdates(r.Context())
		if err != nil {
			http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, "# TYPE musicbot_updates_quarantined gauge\nmusicbot_updates_quarantined %d\n", quarantined)
		da, dw, _ := a.downloads.Snapshot()
		la, lw, _ := a.lookups.Snapshot()
		aa, aw, _ := a.archives.Snapshot()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		stats := snapshot.stats
		_, _ = fmt.Fprintf(w, "musicbot_downloads_total{result=\"ok\"} %d\nmusicbot_downloads_total{result=\"partial\"} %d\nmusicbot_downloads_total{result=\"failed\"} %d\nmusicbot_downloads_total{result=\"cancelled\"} %d\nmusicbot_youtube_cookie_errors_total %d\nmusicbot_cache_hits_total %d\nmusicbot_searches_total %d\nmusicbot_rate_limited_total %d\nmusicbot_queue_rejected_total %d\nmusicbot_users %d\nmusicbot_cached_tracks %d\nmusicbot_downloads_active %d\nmusicbot_downloads_queued %d\nmusicbot_lookups_active %d\nmusicbot_lookups_queued %d\nmusicbot_archives_active %d\nmusicbot_archives_queued %d\n",
			stats.DownloadsOK, stats.DownloadsPartial, stats.DownloadsFailed, stats.Cancelled, stats.CookieErrors, stats.CacheHits, stats.Searches, stats.RateLimited, stats.QueueRejected, stats.UniqueUsers, stats.CachedTracks, da, dw, la, lw, aa, aw)
		_, _ = fmt.Fprint(w, "# HELP musicbot_counter_total persistent counters from the SQLite counters table\n# TYPE musicbot_counter_total counter\n")
		for _, name := range snapshot.counterNames {
			_, _ = fmt.Fprintf(w, "musicbot_counter_total{name=\"%s\"} %d\n", prometheusLabel(name), snapshot.counters[name])
		}
		_, _ = fmt.Fprint(w, "# HELP musicbot_cache_hit_ratio share of confirmed track deliveries served from existing cache\n# TYPE musicbot_cache_hit_ratio gauge\n")
		_, _ = fmt.Fprintf(w, "musicbot_cache_hit_ratio %.4f\n", snapshot.cacheHitRatio)
		for _, stage := range snapshot.modeStages {
			_, _ = fmt.Fprintf(w, "musicbot_media_stage_samples{stage=\"%s\",source=\"%s\",mode=\"%s\"} %d\nmusicbot_media_stage_success_ratio{stage=\"%s\",source=\"%s\",mode=\"%s\"} %.4f\nmusicbot_media_stage_p95_seconds{stage=\"%s\",source=\"%s\",mode=\"%s\"} %.6f\n",
				prometheusLabel(stage.Stage), prometheusLabel(stage.Source), prometheusLabel(stage.Mode), stage.Count,
				prometheusLabel(stage.Stage), prometheusLabel(stage.Source), prometheusLabel(stage.Mode), float64(stage.OK)/float64(max(stage.Count, 1)),
				prometheusLabel(stage.Stage), prometheusLabel(stage.Source), prometheusLabel(stage.Mode), stage.P95.Seconds())
		}
		for _, stage := range snapshot.variantStages {
			labels := fmt.Sprintf("stage=\"%s\",source=\"%s\",mode=\"%s\",format=\"%s\",quality=\"%s\"", prometheusLabel(stage.Stage), prometheusLabel(stage.Source), prometheusLabel(stage.Mode), prometheusLabel(stage.Format), prometheusLabel(stage.Quality))
			_, _ = fmt.Fprintf(w, "musicbot_media_variant_samples{%s} %d\nmusicbot_media_variant_success_p95_seconds{%s} %.6f\nmusicbot_media_variant_failure_p95_seconds{%s} %.6f\n", labels, stage.Count, labels, stage.P95.Seconds(), labels, stage.FailedP95.Seconds())
		}
		_, _ = fmt.Fprint(w, "# HELP musicbot_stage_seconds stage latency quantiles over the last hour\n# TYPE musicbot_stage_seconds gauge\n# HELP musicbot_stage_ok_ratio share of successful stage samples over the last hour\n# TYPE musicbot_stage_ok_ratio gauge\n")
		for _, stage := range snapshot.stages {
			stageLabel, sourceLabel := prometheusLabel(stage.Stage), prometheusLabel(stage.Source)
			_, _ = fmt.Fprintf(w, "musicbot_stage_seconds{stage=\"%s\",source=\"%s\",quantile=\"0.5\"} %.6f\nmusicbot_stage_seconds{stage=\"%s\",source=\"%s\",quantile=\"0.95\"} %.6f\nmusicbot_stage_ok_ratio{stage=\"%s\",source=\"%s\"} %.4f\n",
				stageLabel, sourceLabel, stage.P50.Seconds(), stageLabel, sourceLabel, stage.P95.Seconds(), stageLabel, sourceLabel, float64(stage.OK)/float64(max(stage.Count, 1)))
		}
	})
	return mux
}

// prometheusLabel escapes a label value for the Prometheus text exposition
// format: backslash, double quote and newline are the only special characters.
func prometheusLabel(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "\n", "\\n")
	return strings.ReplaceAll(value, "\"", "\\\"")
}

const metricsCacheTTL = 30 * time.Second

// metricsSnapshot holds every SQLite-derived value exported on /metrics.
type metricsSnapshot struct {
	stats         statsSnapshot
	counters      map[string]int64
	counterNames  []string
	stages        []stagePerformance
	modeStages    []stagePerformance
	variantStages []stagePerformance
	cacheHitRatio float64
}

// metricsCache memoises the SQLite aggregates for metricsCacheTTL so frequent
// scrapes do not re-read the samples table on every request.
type metricsCache struct {
	mu           sync.Mutex
	ttl          time.Duration
	now          func() time.Time
	snapshot     metricsSnapshot
	computedAt   time.Time
	computations int
}

func (c *metricsCache) get(ctx context.Context, state *store) (metricsSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	ttl := c.ttl
	if ttl <= 0 {
		ttl = metricsCacheTTL
	}
	current := now()
	if !c.computedAt.IsZero() && current.Sub(c.computedAt) < ttl {
		return c.snapshot, nil
	}
	if state == nil {
		return metricsSnapshot{}, errors.New("store unavailable")
	}
	c.computations++
	snapshot, err := computeMetricsSnapshot(ctx, state, current.Add(-time.Hour))
	if err != nil {
		if c.computedAt.IsZero() {
			return metricsSnapshot{}, err
		}
		return c.snapshot, nil
	}
	c.snapshot, c.computedAt = snapshot, current
	return snapshot, nil
}

func computeMetricsSnapshot(ctx context.Context, state *store, since time.Time) (metricsSnapshot, error) {
	stats, err := state.stats(ctx)
	if err != nil {
		return metricsSnapshot{}, err
	}
	counters := stats.counters
	samples, err := state.mediaStageSamples(ctx, since)
	if err != nil {
		return metricsSnapshot{}, err
	}
	snapshot := metricsSnapshot{stats: stats, counters: counters, counterNames: make([]string, 0, len(counters))}
	for name := range counters {
		snapshot.counterNames = append(snapshot.counterNames, name)
	}
	sort.Strings(snapshot.counterNames)
	snapshot.stages = aggregateStagePerformance(samples, false)
	snapshot.modeStages = aggregateMediaPerformance(samples, true, false)
	snapshot.variantStages = aggregateStagePerformance(samples, true)
	snapshot.cacheHitRatio = stats.cacheHitRatio()
	return snapshot, nil
}

// A small recovery margin prevents repeated warnings around the threshold.
func diskNotice(warned bool, free, floor int64, err error) (bool, string) {
	if err == nil {
		if !warned && free < floor {
			return true, "admin_disk_warning"
		}
		if warned && free >= floor+floor/10 {
			return false, "admin_disk_recovered"
		}
	}
	return warned, ""
}

func (a *app) startDiskMonitor(ctx context.Context) {
	if len(a.administratorIDs(ctx)) == 0 || ctx.Err() != nil {
		return
	}
	go func() {
		ticker := time.NewTicker(a.cfg.DiskCheckInterval)
		defer ticker.Stop()
		warned := false
		for ctx.Err() == nil {
			var stat syscall.Statfs_t
			err := syscall.Statfs(filepath.Clean(a.downloader.downloadDir), &stat)
			free := int64(stat.Bavail * uint64(stat.Bsize))
			next, key := diskNotice(warned, free, a.cfg.DiskWarningBytes, err)
			if key != "" {
				for _, adminID := range a.administratorIDs(ctx) {
					lang := a.langOrDefault(adminID)
					a.sendTextContext(ctx, adminID, locale.Text(key, lang, "free", humanSize(free, lang)), "", nil)
				}
			}
			warned = next
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}
