package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"musicbot/src/internal/settings"
)

// Opt-in: real session files and links stay outside the repository. No URLs,
// cookie values, tokens or extractor JSON are printed on this path.
// With VK_MUSIC_LIVE_PROD_CONFIG set the file limit comes from loadConfig (MAX_FILE_SIZE,
// TELEGRAM_API_URL), i.e. the limit production runs with; otherwise the 50 MiB default applies.
func TestVKMusicLive(t *testing.T) {
	input := os.Getenv("VK_MUSIC_LIVE_INPUTS")
	if input == "" {
		t.Skip("set VK_MUSIC_LIVE_INPUTS and VK_COOKIES_FILE for live verification")
	}
	var inputs struct{ Tracks []string }
	data, err := os.ReadFile(input)
	if err != nil {
		t.Fatal("cannot read private VK live inputs")
	}
	if json.Unmarshal(data, &inputs) != nil || len(inputs.Tracks) == 0 {
		t.Fatal("invalid private VK live inputs")
	}
	bin := os.Getenv("VK_MUSIC_LIVE_YTDLP")
	if bin == "" {
		bin, err = exec.LookPath("yt-dlp")
		if err != nil {
			t.Fatal(err)
		}
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := settings.ProxyURL("VK_PROXY")
	if err != nil {
		t.Fatal(err)
	}
	// Read the limit the way the bot does: a local Bot API server raises MAX_FILE_SIZE, and the
	// package default alone would reject long tracks that production delivers.
	limit := maxFileSize
	if os.Getenv("VK_MUSIC_LIVE_PROD_CONFIG") != "" {
		cfg, err := settings.Load()
		if err != nil {
			t.Fatal(err)
		}
		limit = cfg.MaxFileSize
	}
	pace, err := settings.VKSingleSleepMS()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("live VK verification with max_file_size=%d (%.0f MiB)", limit, float64(limit)/(1024*1024))
	d := &downloader{bin: bin, ffmpegBin: ffmpeg, downloadDir: t.TempDir(), vkCookiesFile: os.Getenv("VK_COOKIES_FILE"), vkProxy: proxy, vkSingleSleepMS: pace, probeCache: newProbeJSONCache(), maxFileSize: limit}
	for i, raw := range inputs.Tracks {
		t.Run(strconv.Itoa(i+1), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			started := time.Now()
			preview, err := d.preview(ctx, raw)
			if err != nil {
				t.Fatal(err)
			}
			previewTime := time.Since(started)
			if preview.DurationSeconds <= 0 || preview.IsPlaylist || preview.TrackCount != 1 || preview.Extractor != "vk_music" {
				t.Fatal("invalid live VK track preview")
			}
			results, err := d.downloadRangeWithPreview(ctx, raw, "mp3", "best", 0, 0, preview, nil)
			defer d.clearSessions(results)
			if err != nil || len(results) != 1 {
				t.Fatalf("VK download failed: %v", err)
			}
			if results[0].FilePath == "" || results[0].Error != "" {
				t.Fatal(results[0].Error)
			}
			stat, err := os.Stat(results[0].FilePath)
			if err != nil {
				t.Fatal("missing final VK audio")
			}
			t.Logf("full audio verified: duration=%ds bytes=%d preview=%s total=%s", results[0].DurationSeconds, stat.Size(), previewTime.Round(time.Millisecond), time.Since(started).Round(time.Millisecond))
		})
	}
}

// TestVKMusicLiveAlbum covers the session-only playlist probe without downloading
// the whole album. It uses the same isolated cookie jar as production.
func TestVKMusicLiveAlbum(t *testing.T) {
	rawURL := os.Getenv("VK_MUSIC_LIVE_ALBUM")
	if rawURL == "" {
		t.Skip("set VK_MUSIC_LIVE_ALBUM and VK_COOKIES_FILE for live verification")
	}
	bin := os.Getenv("VK_MUSIC_LIVE_YTDLP")
	if bin == "" {
		var err error
		bin, err = exec.LookPath("yt-dlp")
		if err != nil {
			t.Fatal(err)
		}
	}
	d := &downloader{
		bin:           bin,
		downloadDir:   t.TempDir(),
		vkCookiesFile: os.Getenv("VK_COOKIES_FILE"),
		probeCache:    newProbeJSONCache(),
	}
	proxy, err := settings.ProxyURL("VK_PROXY")
	if err != nil {
		t.Fatal(err)
	}
	d.vkProxy = proxy
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	preview, err := d.preview(ctx, rawURL)
	if err != nil {
		t.Fatal(err)
	}
	if !preview.IsPlaylist || preview.TrackCount == 0 || preview.Extractor != "vk_music" {
		t.Fatal("invalid live VK album preview")
	}
	t.Logf("album preview verified: tracks=%d", preview.TrackCount)
}
