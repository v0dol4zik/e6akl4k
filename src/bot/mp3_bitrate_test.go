package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDownloadMP3Bitrate(t *testing.T) {
	ytdlp, err := exec.LookPath("yt-dlp")
	if err != nil {
		t.Skip("requires yt-dlp")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires ffmpeg")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires ffprobe")
	}
	fixture := t.TempDir()
	run := func(t *testing.T, bin string, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", filepath.Base(bin), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	for _, kbps := range []string{"128", "320"} {
		run(t, ffmpeg, "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=445:sample_rate=44100:duration=2",
			"-metadata", "comment="+strings.Repeat("x", 2048), "-c:a", "libmp3lame", "-b:a", kbps+"k", filepath.Join(fixture, kbps+".mp3"))
	}
	run(t, ffmpeg, "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=445:sample_rate=8000:duration=2", filepath.Join(fixture, "low.m4a"))

	t.Setenv("TEST_AUDIO_YTDLP", ytdlp)
	bin := filepath.Join(fixture, "yt-dlp")
	// Use real yt-dlp with only local media or the supplied local probe dump.
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
max_sleep=
for arg do
    shift
    case "$arg" in http://*|https://*) exit 92 ;; esac
    if [ -n "$max_sleep" ]; then arg=0; max_sleep=; fi
    if [ "$arg" = --max-sleep-interval ]; then max_sleep=1; fi
    set -- "$@" "$arg"
done
exec "$TEST_AUDIO_YTDLP" --enable-file-urls "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}

	download := func(t *testing.T, input, quality string, vk bool) downloadResult {
		t.Helper()
		fileURL := (&url.URL{Scheme: "file", Path: input}).String()
		d := &downloader{bin: bin, ffmpegBin: "ffmpeg", downloadDir: t.TempDir(), maxFileSize: maxFileSize}
		raw, preview := fileURL, mediaPreview{}
		if vk {
			// Run the VK cached-probe path without provider requests, cookies or thumbnails.
			raw = "https://vk.ru/audio1_2"
			info := &mediaInfo{ID: "1_2", Title: "Fixture", Duration: 2, Extractor: "vk_music", WebpageURL: raw}
			preview = mediaPreview{URL: raw, SourceID: info.ID, Extractor: info.Extractor, TrackCount: 1, probe: info, probedAt: time.Now()}
			data, err := json.Marshal(map[string]any{
				"id": info.ID, "title": info.Title, "duration": info.Duration, "extractor": info.Extractor,
				"webpage_url": raw, "url": fileURL, "ext": strings.TrimPrefix(filepath.Ext(input), "."), "vcodec": "none",
			})
			if err != nil {
				t.Fatal(err)
			}
			d.probeCache = newProbeJSONCache()
			d.probeCache.store(raw, data, false)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		results, err := d.downloadRangeWithPreview(ctx, raw, "mp3", quality, 0, 0, preview, nil)
		if err != nil || len(results) != 1 {
			t.Fatalf("download results=%+v err=%v", results, err)
		}
		return results[0]
	}
	for _, source := range []string{"yt-dlp", "vk"} {
		vk := source == "vk"
		for _, tc := range []struct {
			input, quality string
			wantRate       int
			passthrough    bool
		}{
			{"320.mp3", "128", 128000, false},
			{"128.mp3", "320", 320000, false},
			{"128.mp3", "128", 128000, true},
			{"320.mp3", "320", 320000, true},
			{"128.mp3", "best", 128000, true},
			{"low.m4a", "128", 128000, false},
			{"low.m4a", "320", 320000, false},
			{"low.m4a", "best", 0, false},
		} {
			if vk && tc.passthrough && tc.quality != "best" {
				continue // Upstream's VK-only encoder still handles fixed bitrates.
			}
			t.Run(source+"/"+tc.input+"-to-"+tc.quality, func(t *testing.T) {
				input := filepath.Join(fixture, tc.input)
				result := download(t, input, tc.quality, vk)
				if result.Error != "" || filepath.Ext(result.FilePath) != ".mp3" || result.Quality != tc.quality || !strings.HasSuffix(result.CacheKey, ":mp3:"+tc.quality) {
					t.Fatalf("unexpected result: %+v", result)
				}
				stream := run(t, ffprobe, "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name,bit_rate", "-of", "csv=p=0", result.FilePath)
				if !strings.HasPrefix(stream, "mp3,") || (tc.wantRate > 0 && stream != fmt.Sprintf("mp3,%d", tc.wantRate)) {
					t.Fatalf("wanted MP3, requested bitrate %d, got %q", tc.wantRate, stream)
				}
				if tc.passthrough {
					hash := func(path string) string {
						return run(t, ffmpeg, "-nostdin", "-loglevel", "error", "-i", path, "-map", "0:a:0", "-c:a", "copy", "-f", "hash", "-")
					}
					if hash(input) != hash(result.FilePath) {
						t.Fatal("passthrough changed the encoded audio stream")
					}
				}
			})
		}
		t.Run(source+"/reject_wrong_encoder_output", func(t *testing.T) {
			t.Setenv("TEST_AUDIO_FFMPEG", ffmpeg)
			t.Setenv("TEST_AUDIO_WRONG_OUTPUT", filepath.Join(fixture, "320.mp3"))
			wrapper := t.TempDir()
			marker := filepath.Join(wrapper, "encoder-called")
			t.Setenv("TEST_AUDIO_ENCODER_MARKER", marker)
			t.Setenv("PATH", wrapper+string(os.PathListSeparator)+os.Getenv("PATH"))
			if err := os.WriteFile(filepath.Join(wrapper, "ffmpeg"), []byte(`#!/bin/sh
case " $* " in
    *" -c:a libmp3lame "*)
        for last do :; done
        : > "$TEST_AUDIO_ENCODER_MARKER"
        cp "$TEST_AUDIO_WRONG_OUTPUT" "${last#file:}"
        exit $? ;;
esac
exec "$TEST_AUDIO_FFMPEG" "$@"
`), 0700); err != nil {
				t.Fatal(err)
			}
			result := download(t, filepath.Join(fixture, "320.mp3"), "128", vk)
			if result.FilePath != "" || result.Error == "" {
				t.Fatalf("wrong-bitrate output was not rejected: %+v", result)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("wrong-output encoder was not exercised: %v", err)
			}
		})
	}
}
