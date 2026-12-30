package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the real plugin and after_move manifest, using only locally generated noise.
func TestStreamMP3Best(t *testing.T) {
	for _, tool := range []string{"yt-dlp", "ffmpeg", "ffprobe"} {
		bin, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("requires %s", tool)
		}
		t.Setenv("REAL_"+strings.ToUpper(strings.ReplaceAll(tool, "-", "_")), bin)
	}
	root := t.TempDir()
	media := filepath.Join(root, "noise.webm")
	cover := filepath.Join(root, "cover.jpg")
	run := func(bin string, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", bin, err, out)
		}
		return string(out)
	}
	run("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=seed=17:d=4:r=48000", "-c:a", "libopus", media)
	run("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", cover)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/noise.webm":
			requests.Add(1)
			http.ServeFile(w, r, media)
		case "/cover.jpg":
			http.ServeFile(w, r, cover)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	const id = "abcdefghijk"
	const raw = "https://youtu.be/" + id
	input := filepath.Join(root, "input.json")
	dump, err := json.Marshal(map[string]any{
		"id": id, "extractor": "youtube", "title": "Local fixture", "artist": "Testing",
		"webpage_url": raw, "duration": 4, "ext": "webm", "vcodec": "none",
		"acodec": "opus", "url": srv.URL + "/noise.webm", "thumbnail": srv.URL + "/cover.jpg",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, dump, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIXTURE", input)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	ytdlp := filepath.Join(root, "yt-dlp")
	if err := os.WriteFile(ytdlp, []byte(`#!/bin/bash
set -eu
[[ ${!#} == https://youtu.be/abcdefghijk ]]
exec "$REAL_YT_DLP" "${@:1:$#-2}" --proxy '' --load-info-json "$FIXTURE"
`), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ffmpeg"), []byte(`#!/bin/sh
case " $* " in
    *" -i pipe:0 "*)
        touch "$MARKER"
        case "$SCENARIO" in
            broken_pipe) exit 19;;
            split_encoder) case " $* " in *" -f nut -i "*) exit 19;; esac;;
            split_decoder) case " $* " in *" -f nut pipe:1 "*) "$REAL_FFMPEG" "$@"; exit 19;; esac;;
            truncated)
                for out do :; done
                cat >/dev/null
                exec "$REAL_FFMPEG" -nostdin -v error -f lavfi -i anoisesrc=d=0.25 -f mp3 "$out";;
        esac;;
esac
exec "$REAL_FFMPEG" "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}
	var reference string
	for _, tc := range []struct {
		name, quality    string
		enabled, overlap bool
	}{
		{"serial", "best", false, false}, {"stream", "best", true, true},
		{"broken_pipe", "best", true, false}, {"truncated", "best", true, false},
		{"split", "best", true, true}, {"split_decoder", "best", true, false},
		{"split_encoder", "best", true, false}, {"fixed", "128", false, false},
	} {
		dir := t.TempDir()
		marker := filepath.Join(dir, "started")
		t.Setenv("MARKER", marker)
		t.Setenv("SCENARIO", tc.name)
		d := downloader{bin: ytdlp, downloadDir: dir, ffmpegBin: "ffmpeg", maxFileSize: maxFileSize, youtubeMP3Stream: tc.enabled, canSplitMP3: func() bool { return strings.HasPrefix(tc.name, "split") }}
		preview := mediaPreview{URL: raw, SourceID: id, direct: true, TrackCount: 1, DurationSeconds: 4}
		op := newMediaOperation("single")
		op.configure(pendingURL{Preview: preview}, "mp3", tc.quality)
		ctx, cancel := context.WithTimeout(withMediaOperation(t.Context(), op), 30*time.Second)
		recorder := &mediaMetricsRecorder{samples: make(chan mediaStageSample, 32)}
		previous := activeMediaRecorder.Swap(recorder)
		results, err := d.downloadRangeWithPreview(ctx, raw, "mp3", tc.quality, 0, 0, preview, nil)
		activeMediaRecorder.Store(previous)
		cancel()
		if err != nil || len(results) != 1 || results[0].FilePath == "" {
			t.Fatalf("%s: %+v %v", tc.name, results, err)
		}
		defer d.clearSessions(results)
		if n := requests.Swap(0); n != 1 {
			t.Fatalf("%s: %d media fetches", tc.name, n)
		}
		if _, err := os.Stat(marker); (err == nil) != tc.enabled {
			t.Fatalf("%s: stream attempt=%v", tc.name, err)
		}
		if props := op.stream.Load(); props == nil || props.seconds != 4 || props.codec != "opus" || props.split != (tc.name == "split") {
			t.Fatalf("%s: stream properties = %+v", tc.name, props)
		}
		counts := map[string]int{}
		for len(recorder.samples) > 0 {
			counts[(<-recorder.samples).Stage]++
		}
		for _, stage := range []string{
			"extract_startup", "extract_metadata", "extract_to_metadata", "extract_selection", "extract_assets",
			"transfer_setup", "transfer_first_block", "transfer_remaining", "mp3_overlap", "mp3_encode",
			"cover_convert", "mp3_finish", "audio_extract", "audio_tags", "cover_embed",
		} {
			want := tc.enabled
			switch stage {
			case "extract_startup", "extract_metadata":
				want = tc.enabled || tc.quality != "best"
			case "extract_to_metadata":
				want = !tc.enabled && tc.quality == "best"
			case "extract_selection", "extract_assets", "transfer_setup", "transfer_first_block", "transfer_remaining":
				want = true
			case "mp3_overlap", "mp3_encode":
				want = tc.overlap
			}
			if (counts[stage] == 1) != want || counts[stage] > 1 {
				t.Errorf("%s: unexpected %s count in %v", tc.name, stage, counts)
			}
		}
		file := results[0].FilePath
		if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(file), "*.encoding.part")); len(matches) > 0 {
			t.Fatal(matches)
		}
		summary := run("ffprobe", "-v", "error", "-show_entries", "stream=codec_name:format=duration:format_tags=title,artist", "-of", "json", file)
		for _, want := range []string{"mp3", "mjpeg", "Local fixture", "Testing"} {
			if !strings.Contains(summary, want) {
				t.Fatalf("%s: %s", tc.name, summary)
			}
		}
		if tc.quality != "best" {
			if rate := run("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=bit_rate", "-of", "csv=p=0", file); strings.TrimSpace(rate) != "128000" {
				t.Fatalf("%s: unexpected bitrate %s", tc.name, rate)
			}
			continue
		}
		for _, stream := range []string{"a", "v"} {
			summary += run("ffmpeg", "-nostdin", "-v", "error", "-i", file, "-map", fmt.Sprintf("0:%s:0", stream), "-c", "copy", "-f", "hash", "-")
		}
		if reference == "" {
			reference = summary
		} else if summary != reference {
			t.Fatalf("%s: %s != %s", tc.name, summary, reference)
		}
	}
}

func TestSeparateDecoderAdmission(t *testing.T) {
	a := newApp(t.Context(), nil, nil)
	if a.canSplitMP3() {
		t.Fatal("no admission")
	}
	_, done, err := a.downloads.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if !a.canSplitMP3() {
		t.Fatal("idle second CPU")
	}
	_, release, err := a.archives.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if a.canSplitMP3() {
		t.Fatal("archive in progress")
	}
	release()
	_, other, err := a.downloads.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer other()
	if a.canSplitMP3() {
		t.Fatal("concurrent downloads")
	}
}
