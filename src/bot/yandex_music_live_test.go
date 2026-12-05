package main

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"musicbot/src/internal/settings"
)

// Opt-in production-path check. The URL and session stay outside the repository,
// and the test never prints cookies, signed media URLs or extractor JSON.
func TestYandexMusicLive(t *testing.T) {
	rawURL := os.Getenv("YANDEX_MUSIC_LIVE_URL")
	if rawURL == "" {
		t.Skip("set YANDEX_MUSIC_LIVE_URL and YANDEX_COOKIES_FILE for live verification")
	}
	bin := os.Getenv("YANDEX_MUSIC_LIVE_YTDLP")
	if bin == "" {
		var err error
		bin, err = exec.LookPath("yt-dlp")
		if err != nil {
			t.Fatal(err)
		}
	}
	proxy, err := settings.ProxyURL("YANDEX_PROXY")
	if err != nil {
		t.Fatal(err)
	}
	fallback, err := settings.ProxyURL("YANDEX_FALLBACK_PROXY")
	if err != nil {
		t.Fatal(err)
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	d := &downloader{
		bin:                 bin,
		ffmpegBin:           ffmpeg,
		downloadDir:         t.TempDir(),
		yandexCookiesFile:   os.Getenv("YANDEX_COOKIES_FILE"),
		yandexProxy:         proxy,
		yandexFallbackProxy: fallback,
		maxFileSize:         maxFileSize,
		probeCache:          newProbeJSONCache(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	preview, err := d.preview(ctx, rawURL)
	if err != nil {
		t.Fatal(err)
	}
	if preview.DurationSeconds <= 0 || preview.IsPlaylist || preview.TrackCount != 1 {
		t.Fatal("invalid live Yandex Music track preview")
	}
	results, err := d.downloadRangeWithPreview(ctx, rawURL, "mp3", "best", 0, 0, preview, nil)
	defer d.clearSessions(results)
	if err != nil || len(results) != 1 {
		t.Fatalf("Yandex Music download failed: %v", err)
	}
	if results[0].FilePath == "" || results[0].Error != "" {
		t.Fatal(results[0].Error)
	}
	stat, err := os.Stat(results[0].FilePath)
	if err != nil {
		t.Fatal("missing final Yandex Music audio")
	}
	t.Logf("full audio verified: duration=%ds bytes=%d", results[0].DurationSeconds, stat.Size())
}
