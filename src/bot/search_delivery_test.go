package main

import (
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// All paths select the same video. Record subprocesses, not timing on the
// machine running the test. The fake tool writes only a local placeholder.
func TestSearchSingleExtraction(t *testing.T) {
	for _, path := range []string{"manual", "preference", "voice", "inline", "disabled", "mismatch", "playlist"} {
		t.Run(path, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			a.cfg.YouTubeSingleExtract = path != "disabled"
			bin, dir := fixtureMediaTool(t, false, ":")
			a.downloader.bin = bin
			const url = "https://www.youtube.com/watch?v=aaaaaaaaaaa"
			item := inlineCandidate{URL: url, SourceID: "aaaaaaaaaaa", Extractor: "youtube", Title: "Track", Duration: "3:00"}
			switch path {
			case "inline":
				a.cfg.CacheChatID = 11
				a.downloadInline(a.ctx, 10, "example", item, "en")
			case "voice":
				k, err := a.storeRecognizedCandidate(newMediaOperation("single"), 10, 10, item)
				if err != nil {
					t.Fatal(err)
				}
				a.handleCallback(batchCallback("dl:mp3:320:" + k))
			case "manual", "preference", "disabled":
				search := filepath.Join(dir, "search")
				script := `#!/bin/sh
case "$*" in *ytsearch*) echo '{"entries":[{"id":"aaaaaaaaaaa","title":"Track","duration":180,"uploader":"Artist"}]}'; exit 0;; esac
exec "` + bin + `" "$@"
`
				if err := os.WriteFile(search, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				a.downloader.bin = search
				if path == "preference" {
					if err := a.setPreference(10, "mp3", "best"); err != nil {
						t.Fatal(err)
					}
				}
				a.handlePrivateSearch(batchMessage("Track"), "Track", "en")
				k := h.pendingKey(t)
				a.handleCallback(batchCallback("pick:" + k))
				if path != "preference" {
					a.handleCallback(batchCallback("dl:mp3:best:" + k))
				}
			default:
				if path == "mismatch" {
					item.SourceID = "bbbbbbbbbbb"
				} else {
					item.URL += "&list=PL1"
				}
				k, err := a.storeRecognizedCandidate(newMediaOperation("single"), 10, 10, item)
				if err != nil {
					t.Fatal(err)
				}
				a.handleCallback(batchCallback("dl:mp3:320:" + k))
			}
			calls, err := os.ReadFile(filepath.Join(dir, "calls.log"))
			want := "download:aaaaaaaaaaa\n"
			if path == "disabled" || path == "mismatch" || path == "playlist" {
				want = "probe:aaaaaaaaaaa\n" + want
			}
			if err != nil || string(calls) != want {
				t.Fatalf("calls=%q want %q err=%v", calls, want, err)
			}
			if h.count("sendAudio", h.snapshot()) != 1 {
				t.Fatal("missing or duplicate send")
			}
		})
	}
}

func TestSearchChoiceTiming(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	recorder := &mediaMetricsRecorder{samples: make(chan mediaStageSample, 80)}
	previous := activeMediaRecorder.Swap(recorder)
	defer activeMediaRecorder.Store(previous)
	cacheTrack(t, h.state, "11", "First")
	dispatch := func(u tg.Update) {
		if ok, err := h.state.persistUpdate(t.Context(), u); !ok || err != nil {
			t.Fatal(err)
		}
		job, ok, err := h.state.takeDispatchJob(t.Context(), false)
		if !ok || err != nil || job.received.IsZero() {
			t.Fatal("missing receipt time", err)
		}
		// Dispatcher delays occur AFTER the callback arrived.
		time.Sleep(15 * time.Millisecond)
		if !a.handleJob(job) {
			t.Fatal("update failed")
		}
	}
	dispatch(tg.Update{UpdateID: 1, Message: batchMessage("First")})
	k := h.pendingKey(t)
	p, _ := a.getURL(k, 10, 10)
	if p.operation == nil || p.operation.id == "" {
		t.Fatal("search trace lost before selection")
	}
	time.Sleep(40 * time.Millisecond)
	dispatch(tg.Update{UpdateID: 2, CallbackQuery: batchCallback("pick:" + k)})
	time.Sleep(40 * time.Millisecond)
	dispatch(tg.Update{UpdateID: 3, CallbackQuery: batchCallback("dl:mp3:320:" + k)})
	stages := map[string]int64{}
	for len(recorder.samples) > 0 {
		sample := <-recorder.samples
		stages[sample.Stage] += sample.ElapsedMS
		h.state.recordMediaStage(t.Context(), sample)
	}
	for _, stage := range []string{"lookup_queue", "search_lookup", "search_results", "choice_wait", "selection_to_delivery", "request_first_delivery", "request_processing", "request_total"} {
		if _, ok := stages[stage]; !ok {
			t.Errorf("missing %s in %v", stage, stages)
		}
	}
	if stages["selection_to_delivery"] < 14 || stages["dispatch_queue"] < 43 || stages["first_delivery_processing"] < 43 || stages["choice_wait"] < 78 || stages["request_first_delivery"] < 78 || stages["request_total"]-stages["request_processing"] < 78 {
		t.Fatalf("choice waits not excluded from processing: %v", stages)
	}
	var n int
	if err := h.state.db.QueryRow("SELECT count(DISTINCT stage) FROM media_stage_samples WHERE trace_id=? AND entry_point='text'", p.operation.id).Scan(&n); err != nil || n != len(stages) {
		t.Fatalf("stage correlation: %d / %d, %v", n, len(stages), err)
	}
	checkMigrationValue(t, h.state.db, "SELECT COUNT(*) FROM media_stage_samples WHERE cache_hit=1 AND duration_group='2to6m' AND track_count=1", 1)
	h.snapshot()
	a.cfg.AdminIDs = map[int64]bool{10: true}
	a.handleMessage(lastfmCommand(10, "/perf last"))
	calls := h.snapshot()
	if len(calls) != 1 || !strings.Contains(calls[0].text, "search") || !strings.Contains(calls[0].text, "choice") || !strings.Contains(calls[0].text, "cache") || strings.Contains(calls[0].text, "First") || strings.Contains(calls[0].text, "cached-file") {
		t.Fatalf("missing or unsafe last performance report: %+v", calls)
	}

}

func TestLastPerfIsPersonalAndSeparatesRepeatedInlineSelections(t *testing.T) {
	h := newInlineHarness(t)
	a := h.app
	a.cfg.AdminIDs = map[int64]bool{10: true, 11: true}
	cacheTrack(t, h.state, "11", "First")
	recorder := &mediaMetricsRecorder{samples: make(chan mediaStageSample, 80)}
	previous := activeMediaRecorder.Swap(recorder)
	defer activeMediaRecorder.Store(previous)
	a.handleInlineQuery(inlineQuery("first artist"))
	results, _ := inlineAnswer(t, h)
	chosen := &tg.ChosenInlineResult{ResultID: results[0]["id"].(string), From: &tg.User{ID: 10}}
	a.handleChosenInlineResult(chosen, 1)
	a.handleChosenInlineResult(chosen, 2)
	deliveries := 0
	for len(recorder.samples) > 0 {
		sample := <-recorder.samples
		h.state.recordMediaStage(t.Context(), sample)
		if sample.Stage == "request_first_delivery" {
			deliveries++
		}
	}
	if deliveries != 2 {
		t.Fatalf("deliveries=%d", deliveries)
	}
	h.snapshot()
	a.setLang(10, "ru")
	a.handleMessage(lastfmCommand(10, "/perf last"))
	got := h.snapshot()
	if len(got) != 1 || !strings.Contains(got[0].text, "из кэша") || !strings.Contains(got[0].text, "до показа результатов") {
		t.Fatalf("report: %+v", got)
	}
	a.setLang(11, "en")
	a.handleMessage(lastfmCommand(11, "/perf last"))
	got = h.snapshot()
	if len(got) != 1 || !strings.Contains(got[0].text, "no timings") {
		t.Fatalf("cross-user report: %+v", got)
	}
}
