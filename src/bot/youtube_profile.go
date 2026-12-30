package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"musicbot/src/internal/extractors"
	"musicbot/src/internal/locale"
)

// One fixed-size profile per process. Keep advisory counters out of the
// public search cache, SQLite duration columns and Prometheus labels.
type youtubeProfile struct {
	requests, repeated, reads, values int
	http, deno, pot                   time.Duration
	denoStats                         denoStats
}

type denoStats struct {
	calls   int
	longest time.Duration
}

func (d denoStats) describe(lang string) string {
	return locale.Text("perf_deno_calls", lang, "count", strconv.Itoa(d.calls), "longest", shortDuration(d.longest))
}

func profileNumbers(raw string, count int) ([]int, bool) {
	parts := strings.Split(raw, ":")
	if len(parts) != count {
		return nil, false
	}
	values := make([]int, count)
	for i, s := range parts {
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil || n >= 86400000 {
			return nil, false
		}
		values[i] = int(n)
	}
	return values, true
}

func parseYouTubeProfile(raw string) *youtubeProfile {
	// The original seven fields only reported cumulative Deno time.
	count := strings.Count(raw, ":") + 1
	if count != 7 && count != 9 {
		return nil
	}
	v, ok := profileNumbers(raw, count)
	if !ok || v[0] > 10000 || v[1] >= max(v[0], 1) || v[3] > 10000 || v[4] > v[3] || v[0] == 0 && v[2] != 0 {
		return nil
	}
	p := &youtubeProfile{requests: v[0], repeated: v[1], http: time.Duration(v[2]) * time.Millisecond,
		reads: v[3], values: v[4], deno: time.Duration(v[5]) * time.Millisecond, pot: time.Duration(v[6]) * time.Millisecond}
	if count == 9 {
		calls, peak := v[7], v[8]
		// Each duration is rounded down to whole milliseconds by the plugin.
		if calls > 10000 || peak > v[5] || (calls == 0 && v[5] != 0) || (calls > 0 && int64(v[5]) >= int64(calls)*int64(peak+1)) {
			return nil
		}
		p.denoStats = denoStats{calls: calls, longest: time.Duration(peak) * time.Millisecond}
	}
	return p
}

// Never mix a diagnostic with a provider error, even if a process failed.
func splitSearchProfile(stderr string) (string, *youtubeProfile) {
	const prefix = mediaEventPrefix + "profile:"
	if !strings.Contains(stderr, prefix) {
		return stderr, nil
	}
	var clean strings.Builder
	var result *youtubeProfile
	count := 0
	for line := range strings.SplitAfterSeq(stderr, "\n") {
		if raw, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			count++
			result = parseYouTubeProfile(raw)
		} else {
			clean.WriteString(line)
		}
	}
	if count != 1 {
		result = nil
	}
	return clean.String(), result
}

func profileArgs(root string, search bool) ([]string, error) {
	path := filepath.Join(root, "e6akl4k", "yt_dlp_plugins", "postprocessor")
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(path, "youtube_profile.py"), extractors.YouTubeProfile, 0600); err != nil {
		return nil, err
	}
	if search {
		return []string{"--plugin-dirs", root, "--use-postprocessor", "MusicBotProfile:search=1"}, nil
	}
	return []string{"--use-postprocessor", "MusicBotProfile:when=pre_process"}, nil
}

func (p *youtubeProfile) lines(lang string) []string {
	if p == nil {
		return nil
	}
	var lines []string
	if p.requests > 0 {
		lines = append(lines, fmt.Sprintf("    ↳ %s · %s · %d (%s: %d)", locale.Text("perf_http_open", lang), shortDuration(p.http), p.requests, locale.Text("perf_same_url", lang), p.repeated))
	}
	if p.reads > 0 {
		lines = append(lines, fmt.Sprintf("    ↳ %s · %d/%d", locale.Text("perf_disk_cache", lang), p.values, p.reads))
	}
	if p.deno > 0 || p.denoStats.calls > 0 {
		line := "    ↳ Deno · " + shortDuration(p.deno)
		if p.denoStats.calls > 0 {
			line += " · " + p.denoStats.describe(lang)
		}
		lines = append(lines, line)
	}
	if p.pot > 0 {
		lines = append(lines, "    ↳ PO Token · "+shortDuration(p.pot))
	}
	return lines
}
