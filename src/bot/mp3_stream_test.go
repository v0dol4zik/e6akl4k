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
func TestStreamMP3(t *testing.T) {
	for _, tool := range []string{"yt-dlp", "ffmpeg", "ffprobe"} {
		bin, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("requires %s", tool)
		}
		t.Setenv("REAL_"+strings.ToUpper(strings.ReplaceAll(tool, "-", "_")), bin)
	}
	root := t.TempDir()
	media := filepath.Join(root, "noise.webm")
	aac := filepath.Join(root, "noise.m4a")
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
	run("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=seed=17:d=4:r=48000", "-c:a", "libopus", "-b:a", "192k", "-vbr", "off", media)
	run("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=seed=17:d=4:r=8000", "-c:a", "aac", aac)
	run("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", cover)
	webp := filepath.Join(root, "cover.webp")
	run("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=c=blue:s=64x64", "-frames:v", "1", webp)
	data, err := os.ReadFile(media)
	if err != nil {
		t.Fatal(err)
	}
	waitForMarker := func(path, token string) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), token) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("no %q in %s during transfer", token, path)
	}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/noise.webm":
			requests.Add(1)
			if r.URL.Query().Has("resume") {
				const offset = 32*1024 + 19 // Disconnect mid-block.
				if header := r.Header.Get("Range"); header == "" {
					w.Header().Set("Content-Length", fmt.Sprint(len(data)))
					_, _ = w.Write(data[:offset])
					return
				} else if header != fmt.Sprintf("bytes=%d-", offset) {
					t.Errorf("unexpected resume range %q", header)
				}
			}
			if delay := r.URL.Query().Get("pause"); delay != "" {
				if delay == "headers" {
					time.Sleep(220 * time.Millisecond)
				}
				w.Header().Set("Content-Length", fmt.Sprint(len(data)))
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				if delay == "body" {
					time.Sleep(220 * time.Millisecond)
				}
				if delay == "encoder" {
					// One default yt-dlp block should suffice to start FFmpeg.
					_, _ = w.Write(data[:1024])
					w.(http.Flusher).Flush()
					waitForMarker(os.Getenv("MARKER"), "")
					// After a fast burst, progress must not wait for a full block.
					_, _ = w.Write(data[1024 : 31*1024])
					w.(http.Flusher).Flush()
					log := os.Getenv("READ_LOG")
					waitForMarker(log, mediaEventPrefix+"downloading:31744:")
					_, _ = w.Write(data[31*1024 : 32*1024])
					w.(http.Flusher).Flush()
					waitForMarker(log, mediaEventPrefix+"downloading:32768:")
					_, _ = w.Write(data[32*1024:])
					return
				}
				_, _ = w.Write(data)
				return
			}
			http.ServeFile(w, r, media)
		case "/noise.m4a":
			requests.Add(1)
			http.ServeFile(w, r, aac)
		case "/cover.webp":
			http.ServeFile(w, r, webp)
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
	base := map[string]any{
		"id": id, "extractor": "youtube", "title": "Local fixture", "artist": "Testing",
		"webpage_url": raw, "duration": 4, "vcodec": "none",
		"album": "Demo", "track_number": 2, "description": "Metadata test", "upload_date": "20260815",
	}
	t.Setenv("FIXTURE", input)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	ytdlp := filepath.Join(root, "yt-dlp")
	if err := os.WriteFile(ytdlp, []byte(`#!/bin/bash
set -eu
[[ ${!#} == https://youtu.be/abcdefghijk ]]
if [[ "$SCENARIO" == webp* ]]; then
  sed "s/COUNTDOWN/$(($(date +%s)+2))/" "$FIXTURE" >"$FIXTURE.tmp"
  FIXTURE="$FIXTURE.tmp"
fi
# The loopback transfer itself can take just 3 ms. Give Go time to
# consume before_dl before the independent progress.elapsed clock starts.
# A later available_at still governs the two WebP countdown cases.
set -- "${@:1:$#-2}" --sleep-interval 0.1 --proxy '' --load-info-json "$FIXTURE"
if [[ -n "$READ_LOG" ]]; then
  # Match the image's urllib backend and expose every completed HTTP read.
  set -o pipefail
  "$REAL_YT_DLP" "$@" --compat-options prefer-legacy-http-handler --progress-delta 0 2>&1 | tee "$READ_LOG"
  exit
fi
exec "$REAL_YT_DLP" "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ffmpeg"), []byte(`#!/bin/sh
case " $* " in
    *" -bsf:v mjpeg2jpeg "*) if [ "$SCENARIO" = webp_retry ] && [ ! -f "$MARKER.retry" ]; then touch "$MARKER.retry"; echo 'fixture conversion error' >&2; exit 2; fi;;
    *.artwork.mp3*)
        if [ "$SCENARIO" = mux_error ]; then echo 'fixture mux error' >&2; exit 2; fi
        case "$SCENARIO" in
            stream_128|split_320)
                for out do :; done
                out=${out#file:}
                if [ -e "${out%.*.*}.webm" ]; then echo 'source still on disk' >&2; exit 2; fi;;
        esac;;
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
case "$SCENARIO:$*" in
    wrong_bitrate:*" -i pipe:0 "*|wrong_both:*" -c:a libmp3lame "*)
        for arg do
            shift
            if [ "$arg" = 320k ]; then
                arg=128k
                echo attempt >> "$MARKER.wrong"
            fi
            set -- "$@" "$arg"
        done;;
esac
exec "$REAL_FFMPEG" "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}
	reference := map[string]string{}
	for _, tc := range []struct {
		name, quality    string
		enabled, overlap bool
	}{
		{"serial", "best", false, false}, {"stream", "best", true, true},
		{"broken_pipe", "best", true, false}, {"truncated", "best", true, false},
		{"mux_error", "best", true, true}, {"split", "best", true, true}, {"split_decoder", "best", true, false},
		{"split_encoder", "best", true, false},
		{"serial_128", "128", false, false}, {"stream_128", "128", true, true},
		{"serial_320", "320", false, false}, {"split_320", "320", true, true},
		{"resume_320", "320", true, true},
		{"wrong_bitrate", "320", true, false}, {"wrong_both", "320", true, false},
		{"serial_aac", "320", false, false}, {"aac", "320", true, false},
		{"serial_webp", "best", false, false}, {"webp", "best", true, true}, {"webp_retry", "best", true, true},
		{"serial_chapters", "best", false, false}, {"chapters", "best", true, true},
		{"serial_none", "best", false, false}, {"none", "best", true, true},
	} {
		variant := "jpeg"
		base["ext"], base["acodec"] = "webm", "opus"
		base["url"] = srv.URL + "/noise.webm"
		switch tc.name {
		case "stream":
			base["url"] = srv.URL + "/noise.webm?pause=headers"
		case "serial_128":
			base["url"] = srv.URL + "/noise.webm?pause=body"
		case "stream_128", "split_320":
			base["url"] = srv.URL + "/noise.webm?pause=encoder"
		case "resume_320":
			base["url"] = srv.URL + "/noise.webm?resume"
		}
		base["thumbnail"] = srv.URL + "/cover.jpg"
		delete(base, "available_at")
		delete(base, "chapters")
		switch {
		case strings.HasSuffix(tc.name, "aac"):
			variant = "aac"
			base["ext"], base["acodec"] = "m4a", "aac"
			base["url"] = srv.URL + "/noise.m4a"
		case strings.Contains(tc.name, "webp"):
			variant = "webp"
			base["thumbnail"] = srv.URL + "/cover.webp"
			if tc.enabled {
				base["available_at"] = "COUNTDOWN"
			}
		case strings.HasSuffix(tc.name, "chapters"):
			variant = "chapters"
			base["chapters"] = []map[string]any{{"title": "Intro", "start_time": 0, "end_time": 2}, {"title": "Outro", "start_time": 2, "end_time": 4}}
		case strings.HasSuffix(tc.name, "none"):
			variant = "none"
			delete(base, "thumbnail")
		}
		dump, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(input, []byte(strings.ReplaceAll(string(dump), `"COUNTDOWN"`, "COUNTDOWN")), 0600); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		marker := filepath.Join(dir, "started")
		t.Setenv("MARKER", marker)
		t.Setenv("SCENARIO", tc.name)
		var readLog string
		if tc.overlap && tc.quality != "best" {
			readLog = marker + ".progress"
		}
		t.Setenv("READ_LOG", readLog)
		split := strings.HasPrefix(tc.name, "split")
		d := downloader{bin: ytdlp, downloadDir: dir, ffmpegBin: "ffmpeg", maxFileSize: maxFileSize, youtubeMP3Stream: tc.enabled, canSplitMP3: func() bool { return split }}
		preview := mediaPreview{URL: raw, SourceID: id, direct: true, TrackCount: 1, DurationSeconds: 4}
		op := newMediaOperation("single")
		op.configure(pendingURL{Preview: preview}, "mp3", tc.quality)
		ctx, cancel := context.WithTimeout(withMediaOperation(t.Context(), op), 30*time.Second)
		recorder := &mediaMetricsRecorder{samples: make(chan mediaStageSample, 32)}
		previous := activeMediaRecorder.Swap(recorder)
		results, err := d.downloadRangeWithPreview(ctx, raw, "mp3", tc.quality, 0, 0, preview, nil)
		activeMediaRecorder.Store(previous)
		cancel()
		if err != nil || len(results) != 1 {
			t.Fatalf("%s: %+v %v", tc.name, results, err)
		}
		defer d.clearSessions(results)
		wantRequests := int32(1)
		if tc.name == "resume_320" {
			wantRequests++
		}
		if n := requests.Swap(0); n != wantRequests {
			t.Fatalf("%s: %d media fetches", tc.name, n)
		}
		if _, err := os.Stat(marker); (err == nil) != (tc.enabled && variant != "aac") {
			t.Fatalf("%s: stream attempt=%v", tc.name, err)
		}
		if readLog != "" {
			checkMP3ReadSizes(t, readLog, len(data))
		}
		if tc.name == "wrong_both" {
			if attempts, err := os.ReadFile(marker + ".wrong"); err != nil || string(attempts) != "attempt\nattempt\n" {
				t.Fatalf("expected two wrong-bitrate encodes: %q, %v", attempts, err)
			}
			if results[0].FilePath != "" || results[0].Error == "" {
				t.Fatalf("accepted invalid fallback: %+v", results[0])
			}
			continue
		}
		if results[0].FilePath == "" || results[0].Error != "" || results[0].Quality != tc.quality || !strings.HasSuffix(results[0].CacheKey, ":mp3:"+tc.quality) {
			t.Fatalf("%s: unexpected result: %+v", tc.name, results[0])
		}
		if props := op.stream.Load(); props == nil || props.seconds != 4 || props.codec != base["acodec"] || props.split != (tc.overlap && split) {
			t.Fatalf("%s: stream properties = %+v", tc.name, props)
		}
		counts := map[string]int{}
		for len(recorder.samples) > 0 {
			sample := <-recorder.samples
			counts[sample.Stage]++
			if (tc.name == "stream" || tc.name == "serial_128") && (sample.Stage == "transfer_headers" || sample.Stage == "transfer_body") {
				t.Logf("%s: %s %dms", tc.name, sample.Stage, sample.ElapsedMS)
				if (tc.name == "stream") == (sample.Stage == "transfer_headers") && sample.ElapsedMS < 200 {
					t.Errorf("%s missed delay in %s", tc.name, sample.Stage)
				}
			}
		}
		if tc.name == "stream" || tc.name == "serial_128" {
			if op.stream.Load().profile == nil || counts["transfer_headers"] != 1 || counts["transfer_body"] != 1 {
				t.Errorf("%s missing profile: %+v %v", tc.name, op.stream.Load(), counts)
			}
		}
		for _, stage := range []string{
			"extract_startup", "extract_metadata", "extract_to_metadata", "extract_selection", "extract_assets",
			"transfer_setup", "transfer_first_block", "transfer_remaining", "mp3_overlap", "mp3_encode",
			"cover_convert", "mp3_finish", "audio_extract", "audio_tags", "cover_embed", "tags_cover", "cover_async",
		} {
			want := tc.enabled
			switch stage {
			case "extract_startup", "extract_metadata":
				want = tc.enabled || tc.quality != "best"
			case "extract_to_metadata":
				want = !tc.enabled && tc.quality == "best"
			case "extract_selection", "extract_assets", "transfer_setup", "transfer_first_block", "transfer_remaining":
				want = true
			case "cover_async":
				want = tc.name == "webp"
			case "cover_convert":
				want = tc.enabled && variant != "webp"
			case "tags_cover":
				want = tc.enabled && tc.name != "mux_error" && variant != "chapters" && variant != "none"
			case "audio_tags", "cover_embed":
				want = tc.enabled && (tc.name == "mux_error" || variant == "chapters" || variant == "none")
			case "audio_extract":
				want = tc.enabled && !tc.overlap
			case "mp3_overlap", "mp3_encode":
				want = tc.overlap
			}
			if (counts[stage] == 1) != want || counts[stage] > 1 {
				t.Errorf("%s: unexpected %s count in %v", tc.name, stage, counts)
			}
		}
		if tc.name == "webp_retry" {
			if _, err := os.Stat(marker + ".retry"); err != nil {
				t.Fatal(err)
			}
		}
		file := results[0].FilePath
		if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(file), "*.encoding.part")); len(matches) > 0 {
			t.Fatal(matches)
		}
		summary := run("ffprobe", "-v", "error", "-show_entries", "stream=codec_name:stream_tags=title,comment:format=duration:format_tags=title,artist,album,track,date,comment,description:chapter=start_time,end_time:chapter_tags=title", "-of", "json", file)
		wants := []string{"mp3", "Local fixture", "Testing", "Demo", "Metadata test"}
		streams := []string{"a"}
		if variant != "none" {
			wants = append(wants, "mjpeg", "Cover (front)")
			streams = append(streams, "v")
		}
		if variant == "chapters" {
			wants = append(wants, "Intro", "Outro")
		}
		for _, want := range wants {
			if !strings.Contains(summary, want) {
				t.Fatalf("%s: %s", tc.name, summary)
			}
		}
		if tc.quality != "best" {
			if rate := run("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=bit_rate", "-of", "csv=p=0", file); strings.TrimSpace(rate) != tc.quality+"000" {
				t.Fatalf("%s: unexpected bitrate %s", tc.name, rate)
			}
		}
		for _, stream := range streams {
			summary += run("ffmpeg", "-nostdin", "-v", "error", "-i", file, "-map", fmt.Sprintf("0:%s:0", stream), "-c", "copy", "-f", "hash", "-")
		}
		key := tc.quality + "/" + variant
		if reference[key] == "" {
			reference[key] = summary
		} else if summary != reference[key] {
			t.Fatalf("%s: %s != %s", tc.name, summary, reference[key])
		}
	}
}

func checkMP3ReadSizes(t *testing.T, path string, size int) {
	t.Helper()
	log, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var previous, largest int
	for line := range strings.Lines(string(log)) {
		var downloaded int
		if _, err := fmt.Sscanf(line, mediaEventPrefix+"downloading:%d:", &downloaded); err != nil {
			continue
		}
		if previous == 0 && downloaded != 1024 {
			t.Fatalf("first read = %d bytes", downloaded)
		}
		largest = max(largest, downloaded-previous)
		previous = downloaded
	}
	if previous != size || largest <= 1024 || largest > 16*1024 {
		t.Fatalf("received %d/%d bytes, largest read = %d", previous, size, largest)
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
