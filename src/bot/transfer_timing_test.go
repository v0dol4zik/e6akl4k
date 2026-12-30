package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func captureTimings(t *testing.T) *mediaMetricsRecorder {
	t.Helper()
	r := &mediaMetricsRecorder{samples: make(chan mediaStageSample, 100)}
	previous := activeMediaRecorder.Swap(r)
	t.Cleanup(func() { activeMediaRecorder.Store(previous) })
	return r
}

func TestTransferTimeline(t *testing.T) {
	// Same wall time and final block; only the downloader's clock distinguishes
	// a slow initial response from waiting for a future availability timestamp.
	for _, tc := range []struct {
		name, hint, first, final     string
		setup, initial, availability int64
	}{
		{"availability", "1700000004", "0.201", "0.271", 4300, 201, 4000},
		{"fractional", "1700000003.5", "0.701", "0.771", 3800, 701, 3500},
		{"slow", "NA", "4.201", "4.271", 300, 4201, 0},
		{"no hint", "null", "0.201", "0.271", 4300, 201, 0},
		{"stale hint", "1699999999", "0.201", "0.271", 4300, 201, 0},
		{"inconsistent hint", "1700000004", "4.201", "4.271", 300, 4201, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := captureTimings(t)
			e := newDownloadEvents(t.Context(), nil)
			e.transferAt = time.Unix(1700000000, 0)
			e.event(mediaEventPrefix + `stream:` + tc.hint + `:"opus"`)
			e.event(mediaEventPrefix + "pp:cover_convert:300")
			e.event(mediaEventPrefix + "downloading:0:0")
			e.event(mediaEventPrefix + "downloading:1024:" + tc.first)
			e.event(mediaEventPrefix + "downloading:2048:" + tc.final)
			e.transferDetails(4571*time.Millisecond, tc.final)
			got := map[string]int64{}
			for len(r.samples) > 0 {
				sample := <-r.samples
				got[sample.Stage] = sample.ElapsedMS
			}
			_, hasAvailability := got["transfer_availability"]
			if got["transfer_setup"] != tc.setup || got["cover_convert"] != 300 || got["transfer_first_block"] != tc.initial || got["transfer_remaining"] != 70 || got["transfer_availability"] != tc.availability || hasAvailability != (tc.availability > 0) {
				t.Fatalf("unexpected stages: %v", got)
			}
		})
	}
}

func TestInvalidTransferDetailsDoNotBreakParentStages(t *testing.T) {
	for _, raw := range []string{"NA", "-1", "NaN", "+Inf", "86400", "1:bad", "999999999999999999"} {
		if _, ok := progressElapsed(raw); ok {
			t.Errorf("accepted elapsed %q", raw)
		}
	}
	r := captureTimings(t)
	op := newMediaOperation("single")
	op.tracks = 1
	e := newDownloadEvents(withMediaOperation(t.Context(), op), nil)
	for _, event := range []string{"transfer", `stream:NaN:"<secret>"`, "pp:mp3_finish:1", "downloading:100:NA", "downloading:200:0.1", "finished:512:Inf", "pp:cover_convert:2", "pp:unknown:20", "pp:audio_tags:-1", "pp:cover_embed:86400000", "complete"} {
		_, _ = e.Write([]byte(mediaEventPrefix + event + "\n"))
	}
	if e.size != 512 || op.stream.Load() == nil || op.stream.Load().codec != "" {
		t.Fatalf("unexpected properties or size: %+v, %d", op.stream.Load(), e.size)
	}
	for _, name := range []string{"source_extract", "source_transfer", "source_postprocess"} {
		if len(r.samples) == 0 || (<-r.samples).Stage != name {
			t.Fatalf("missing %s", name)
		}
	}
	// A delayed before_dl marker can make the measured wall time shorter
	// than progress.elapsed. Do not invent a negative preparation interval.
	e.timing = transferTiming{single: true, firstOK: true, first: time.Millisecond, blockOK: true, body: time.Millisecond}
	e.transferDetails(4*time.Millisecond, "0.006")
	if len(r.samples) > 0 {
		t.Fatalf("invalid event leaked: %+v", <-r.samples)
	}
}

func TestLastPerfDownloadDetails(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	a.cfg.AdminIDs = map[int64]bool{10: true}
	r := captureTimings(t)
	op := newMediaOperation("single")
	op.entry = "text"
	op.configure(pendingURL{Preview: mediaPreview{TrackCount: 1}}, "mp3", "best")
	op.searchAttempts.Store(2)
	ctx := withMediaOperation(t.Context(), op)
	logMediaElapsed(ctx, "search_lookup", "youtube", 3*time.Second, 0, true)
	e := newDownloadEvents(ctx, []string{"--print", extractMetadataTemplate})
	e.preparedAt = time.Now().Add(-1200 * time.Millisecond)
	e.preparation.mark("ready", e.preparedAt.Add(350*time.Millisecond))
	e.preparation.mark("metadata", e.preparedAt.Add(900*time.Millisecond))
	e.event(mediaEventPrefix + "profile:3:1:250:2:1:100:38:2:62")
	e.preparation.mark("selected", e.preparedAt.Add(920*time.Millisecond))
	emit := func(event string) { e.event(mediaEventPrefix + event) }
	emit("transfer")
	e.transferAt = time.Now().Add(-4340 * time.Millisecond)
	emit("space:360:NA")
	emit(fmt.Sprintf(`stream:%d:"opus"`, e.transferAt.Unix()+4))
	emit("downloading:1024:0.270")
	emit("block:200:69")
	emit("finished:4194304:0.340")
	emit("mp3_overlap:70")
	emit("pp:mp3_encode:6000")
	emit("pp:mp3_finish:5980")
	emit("pp:audio_extract:50")
	emit("pp:audio_tags:85")
	emit("pp:cover_embed:120")
	emit("complete")
	logMediaElapsed(ctx, "telegram_upload", "telegram", time.Second, 9<<20, true)
	a.finishMedia(ctx, 10, "youtube", true)
	show := func(lang string) string {
		t.Helper()
		for len(r.samples) > 0 {
			h.state.recordMediaStage(t.Context(), <-r.samples)
		}
		h.snapshot()
		a.setLang(10, lang)
		a.handleMessage(lastfmCommand(10, "/perf last"))
		report := h.snapshot()
		if len(report) != 1 {
			t.Fatalf("unexpected response: %+v", report)
		}
		return report[0].text
	}
	for lang, want := range map[string][]string{
		"en": {"time to HTTP headers · 250ms · 3 (same URL: 1)", "Deno · 100ms · calls: 2 · longest: 62ms", "PO Token · 38ms", "yt-dlp cache values · 1/2", "headers to first block · 69ms", "yt-dlp startup · 350ms", "source metadata · 550ms", "format selection · 20ms", "file and cover preparation", "search attempts · 2", "6:00 · opus · 4.0", "output file · 9.0", "60.0×", "availability delay (estimated) · 4s", "time to first block · 270ms", "after first block · 70ms", "MP3 completion", "MP3 format check · 50ms", "writing metadata · 85ms", "embedding cover · 120ms"},
		"ru": {"Deno · 100ms · вызовов: 2 · максимум: 62ms", "до заголовков HTTP · 250ms · 3 (повтор URL: 1)", "от заголовков до блока · 69ms", "запуск yt-dlp · 350ms", "получение данных источника · 550ms", "выбор формата · 20ms", "подготовка файлов и обложки", "попыток поиска · 2", "исходник · 6:00 · opus", "готовый файл · 9.0", "60.0×", "до первого блока · 270ms", "после первого блока · 70ms", "проверка формата MP3 · 50ms", "запись метаданных · 85ms", "встраивание обложки · 120ms"},
	} {
		text := show(lang)
		for _, token := range want {
			if !strings.Contains(text, token) {
				t.Errorf("missing %q in %s", token, text)
			}
		}
	}
	// The parent sums all attempts. The breakdown of just one of them
	// would incorrectly attribute a failed extraction to the successful one.
	logMediaElapsed(ctx, "source_extract", "youtube", 700*time.Millisecond, 0, false)
	logMediaElapsed(ctx, "source_extract", "youtube", time.Second, 0, true)
	logMediaElapsed(ctx, "extract_startup", "youtube", 300*time.Millisecond, 0, true)
	a.finishMedia(ctx, 10, "youtube", true)
	if report := show("en"); strings.Contains(report, "yt-dlp startup") || !strings.Contains(report, "source preparation · 1.7s") {
		t.Fatal(report)
	}
	// A cached second selection on the same keyboard must not inherit details.
	next := op.branch()
	next.configure(pendingURL{Preview: mediaPreview{TrackCount: 1}}, "mp3", "best")
	nextCtx := withMediaOperation(t.Context(), next)
	logMediaElapsed(nextCtx, "telegram_file_id_send", "telegram", time.Millisecond, 0, true, "cache_hit", true)
	a.finishMedia(nextCtx, 10, "youtube", true)
	if report := show("en"); !strings.Contains(report, "cache hit") || strings.Contains(report, "opus") || strings.Contains(report, "MP3 completion") || strings.Contains(report, "search attempts") {
		t.Fatal(report)
	}
}

func TestSearchAttemptsIncludeCookieRetryAndRelaxation(t *testing.T) {
	d, calls := searchFixture(t, `echo "__MUSICBOT_EVENT__/profile:1:0:25:0:0:0:0" >&2
case "$*" in *--cookies*) echo 'HTTP Error 403: Forbidden' >&2; exit 1;; esac
case "$target" in *extra) echo '{"entries":[]}'; exit 0;; esac`)
	d.cookiesFile = filepath.Join(d.downloadDir, "cookies.txt")
	if err := os.WriteFile(d.cookiesFile, []byte("# Netscape HTTP Cookie File\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a := newApp(t.Context(), nil, d)
	for _, want := range []int64{4, 0} {
		op := newMediaOperation("single")
		if _, err := a.runRankedLookup(withMediaOperation(t.Context(), op), "Artist Track extra", 0); err != nil {
			t.Fatal(err)
		}
		if op.searchProfile.Load() != nil {
			t.Fatal("cache hit or retry inherited a partial profile")
		}
		if got := op.branch().searchAttempts.Load(); got != want || calls() != 4 {
			t.Fatalf("got %d attempts, %d calls, want %d attempts", got, calls(), want)
		}
	}
}

func TestExtractTimingMarkers(t *testing.T) {
	for _, tc := range []struct {
		name, events string
		optIn        bool
		want         string
	}{
		{"processor", "ready metadata selected", true, "extract_startup extract_metadata extract_selection extract_assets"},
		{"no processor", "metadata selected", true, "extract_to_metadata extract_selection extract_assets"},
		{"other download", "ready metadata selected", false, ""},
		{"incomplete", "ready metadata", true, ""},
		{"out of order", "selected metadata selected", true, ""},
		{"late startup", "metadata ready selected", true, ""},
		{"duplicate", "ready metadata metadata selected", true, ""},
		{"unexpected data", "ready metadata:sensitive selected", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := captureTimings(t)
			var args []string
			if tc.optIn {
				args = []string{"--print", extractMetadataTemplate}
			}
			e := newDownloadEvents(t.Context(), args)
			out := e.stream()
			for _, marker := range strings.Fields(tc.events + " transfer ready metadata selected") {
				_, _ = out.Write([]byte(mediaEventPrefix + marker[:2]))
				_, _ = out.Write([]byte(marker[2:] + "\n"))
			}
			out.close()
			if len(r.samples) == 0 || (<-r.samples).Stage != "source_extract" {
				t.Fatal("missing parent stage")
			}
			var names []string
			for len(r.samples) > 0 {
				names = append(names, (<-r.samples).Stage)
			}
			if strings.Join(names, " ") != tc.want {
				t.Fatalf("got %v, want %s", names, tc.want)
			}
		})
	}
}
