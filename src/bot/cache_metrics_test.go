package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestDeliveredTrackRatio(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	a.cfg.YouTubeSingleExtract = true
	if err := a.setPreference(10, "mp3", "320"); err != nil {
		t.Fatal(err)
	}
	cacheTrack(t, h.state, "abcdef12345", "A")
	for i, id := range []string{"abcdef12345", "abcdef12346"} {
		a.handleMessage(batchMessage("https://youtu.be/" + id))
		snapshot, err := computeMetricsSnapshot(t.Context(), h.state, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if want := 1 / float64(i+1); snapshot.cacheHitRatio != want {
			t.Errorf("after %d tracks: got %.4f, want %.4f; counters=%v", i+1, snapshot.cacheHitRatio, want, snapshot.counters)
		}
	}
}

func checkTracks(t *testing.T, s *store, total, hits int) {
	t.Helper()
	snapshot, err := computeMetricsSnapshot(t.Context(), s, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	want := float64(hits) / float64(max(total, 1))
	if snapshot.counters["delivered_tracks"] != int64(total) || snapshot.counters["delivered_tracks_cached"] != int64(hits) || snapshot.cacheHitRatio != want {
		t.Fatalf("want %d/%d (%f), got %v (%f)", hits, total, want, snapshot.counters, snapshot.cacheHitRatio)
	}
}

func TestDeliveredTracksPlaylistAndReports(t *testing.T) {
	h := newBatchHarness(t)
	path := filepath.Join(t.TempDir(), "track.mp3")
	if err := os.WriteFile(path, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	cached := downloadResult{Cached: &cachedAudio{FileID: "existing", Format: "mp3"}}
	fresh := downloadResult{FilePath: path}
	report, err := h.app.sendResultsIndividuallyWithSummary(10, []downloadResult{cached, fresh, cached, {Error: "unavailable"}, cached, fresh}, "mp3", "en", false)
	if err != nil || report.Delivered != 5 || report.Failed != 1 {
		t.Fatal(report, err)
	}
	checkTracks(t, h.state, 5, 3)
	body := scrapeMetrics(t, observabilityHandler(h.app))
	if !strings.Contains(body, "musicbot_cache_hit_ratio 0.6000\n") {
		t.Fatal(body)
	}
	h.snapshot()
	h.app.cfg.AdminIDs = map[int64]bool{10: true}
	for lang, labels := range map[string][]string{"ru": {"за всё время", "выдано треков из кэша"}, "en": {"overall", "cached tracks delivered"}} {
		h.app.setLang(10, lang)
		for cmd, want := range map[string]string{"/perf": labels[0] + ": 3/5 (60%)", "/stats": labels[1] + ": 3/5"} {
			h.app.handleMessage(lastfmCommand(10, cmd))
			if calls := h.snapshot(); len(calls) != 1 || !strings.Contains(calls[0].text, want) {
				t.Errorf("%s: %+v", cmd, calls)
			}
		}
	}
}

func TestDeliveredTracksInlineFeedback(t *testing.T) {
	for _, mode := range []string{"ready", "late", "missing edit target", "edit failed", "null", "false", "{}", `"true"`, "broken"} {
		t.Run(mode, func(t *testing.T) {
			h := newInlineHarness(t)
			if mode == "ready" {
				cacheTrack(t, h.state, "11", "First")
			}
			h.app.handleInlineQuery(inlineQuery("first artist"))
			results, _ := inlineAnswer(t, h)
			checkTracks(t, h.state, 0, 0)
			chosen := &tg.ChosenInlineResult{ResultID: results[0]["id"].(string), From: &tg.User{ID: 10}}
			if mode == "ready" {
				h.state.deleteCachedAudio(t.Context(), sourceCacheKey("youtube", "11", "mp3", "320"))
			} else {
				cacheTrack(t, h.state, "11", "First")
				if mode != "missing edit target" {
					chosen.InlineMessageID = "message"
				}
			}
			if mode != "ready" && mode != "late" && mode != "missing edit target" {
				base := h.app.bot.Client.(handlerClient)
				h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if filepath.Base(r.URL.Path) == "editMessageMedia" {
						if mode == "edit failed" {
							fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"rejected"}`)
						} else {
							fmt.Fprintf(w, `{"ok":true,"result":%s}`, mode)
						}
						return
					}
					base.handler.ServeHTTP(w, r)
				})}
			}
			h.app.handleChosenInlineResult(chosen, 1)
			h.app.handleChosenInlineResult(chosen, 1)
			if mode == "ready" || mode == "late" {
				checkTracks(t, h.state, 1, 1)
			} else {
				checkTracks(t, h.state, 0, 0)
			}
		})
	}
}

func TestDeliveredTracksRetryAndWriteFailure(t *testing.T) {
	for _, mode := range []string{"retry", "write failure", "empty response", "wrong media", "null"} {
		t.Run(mode, func(t *testing.T) {
			h := newBatchHarness(t)
			cacheTrack(t, h.state, "abcdef12345", "A")
			if err := h.app.setPreference(10, "mp3", "320"); err != nil {
				t.Fatal(err)
			}
			if mode == "write failure" {
				if _, err := h.state.db.Exec(`CREATE TRIGGER reject_hits BEFORE INSERT ON counters WHEN NEW.name='delivered_tracks_cached' BEGIN SELECT RAISE(FAIL,'test'); END`); err != nil {
					t.Fatal(err)
				}
			}
			attempts := 0
			base := h.app.bot.Client.(handlerClient)
			h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) == "sendAudio" {
					attempts++
					if attempts == 1 && mode == "retry" {
						fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"wait","parameters":{"retry_after":1}}`)
						return
					}
					if mode == "wrong media" {
						fmt.Fprint(w, `{"ok":true,"result":{"message_id":9,"document":{"file_id":"unrelated"}}}`)
						return
					}
					if mode == "null" {
						fmt.Fprint(w, `{"ok":true,"result":null}`)
						return
					}
					if mode == "empty response" {
						fmt.Fprint(w, `{"ok":true,"result":{}}`)
						return
					}
				}
				base.handler.ServeHTTP(w, r)
			})}
			u := tg.Update{UpdateID: 123, Message: batchMessage("https://youtu.be/abcdef12345")}
			if _, err := h.state.persistUpdate(t.Context(), u); err != nil {
				t.Fatal(err)
			}
			if !h.app.handleUpdate(u) || !h.app.handleUpdate(u) {
				t.Fatal("update failed")
			}
			want := 1
			if mode == "retry" {
				want = 2
				checkTracks(t, h.state, 1, 1)
			} else {
				checkTracks(t, h.state, 0, 0)
			}
			if attempts != want {
				t.Fatalf("attempts=%d, want %d", attempts, want)
			}
		})
	}
}

func TestDeliveredTracksLegacyAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	open := func() *store {
		s, err := openStore(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	for _, key := range []string{"cache_hits", "downloads_ok", "downloads_partial", "downloads_failed"} {
		s.incrementBy(t.Context(), key, 100)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	checkTracks(t, s, 0, 0)
	s.recordTracks(nil, 1, true)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	checkTracks(t, s, 1, 1)
	if stats, err := s.stats(t.Context()); err != nil || stats.CacheHits != 100 || stats.DownloadsOK != 100 {
		t.Fatal(stats, err)
	}
}

func TestDeliveredTracksConcurrent(t *testing.T) {
	h := newBatchHarness(t)
	cacheTrack(t, h.state, "11", "A")
	item := pendingURL{URL: "https://youtu.be/11", Preview: mediaPreview{Extractor: "youtube", SourceID: "11"}}
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			_, sent, _, err := h.app.tryCachedDownload(t.Context(), 10, item, "mp3", "320", "en", nil)
			if err != nil || sent == nil {
				t.Errorf("send: %v, %v", sent, err)
			}
			if stats, err := h.state.stats(t.Context()); err != nil || stats.DeliveredTracks != stats.CachedDeliveries {
				t.Errorf("inconsistent snapshot: %+v %v", stats, err)
			}
		})
	}
	wg.Wait()
	checkTracks(t, h.state, 24, 24)
}

func TestDeliveredTracksReceiptBoundaries(t *testing.T) {
	h := newBatchHarness(t)
	s := h.state
	u := tg.Update{UpdateID: 123, Message: batchMessage("tracks")}
	if _, err := s.persistUpdate(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	r := &deliveryReceipt{id: u.UpdateID, store: s, Confirmed: make(map[int]bool)}
	load := func() *deliveryReceipt {
		var data []byte
		if err := s.db.QueryRow(`SELECT receipt FROM delivery_receipts WHERE update_id=123`).Scan(&data); err != nil {
			t.Fatal(err)
		}
		saved := &deliveryReceipt{id: u.UpdateID, store: s}
		if err := json.Unmarshal(data, saved); err != nil {
			t.Fatal(err)
		}
		return saved
	}
	exec := func(query string) {
		if _, err := s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	confirm := func(pos int) { h.app.confirmPositions(r, []confirmedPosition{{pos, true}, {pos, true}}, pos%2 == 1) }
	confirm(1)
	exec(`CREATE TRIGGER reject_hits BEFORE UPDATE ON counters WHEN NEW.name='delivered_tracks_cached' BEGIN SELECT RAISE(FAIL,'test'); END`)
	confirm(3)
	checkTracks(t, s, 1, 1)
	if r.failed || !load().sent(3) {
		t.Fatal("receipt-only fallback failed")
	}
	exec(`DROP TRIGGER reject_hits`)
	confirm(3)
	if err := r.save(); err != nil {
		t.Fatal(err)
	}
	r = load()
	var wg sync.WaitGroup
	for i := range 48 {
		wg.Go(func() { confirm(1 + i%12) })
	}
	wg.Wait()
	checkTracks(t, s, 11, 5)
	if saved := load(); len(saved.Confirmed) != 12 {
		t.Fatal(saved.Confirmed)
	}
	exec(`CREATE TRIGGER reject_receipt BEFORE UPDATE ON delivery_receipts BEGIN SELECT RAISE(FAIL,'test'); END`)
	confirm(13)
	if !r.failed || load().sent(13) {
		t.Fatal("receipt error lost")
	}
	checkTracks(t, s, 11, 5)
}

func TestDeliveredTracksReadyReuse(t *testing.T) {
	h := newInlineHarness(t)
	cacheTrack(t, h.state, "11", "First")
	h.app.handleInlineQuery(inlineQuery("first artist"))
	results, _ := inlineAnswer(t, h)
	id := results[0]["id"].(string)
	selection := func(update int, user int64) tg.Update {
		return tg.Update{UpdateID: update, ChosenInlineResult: &tg.ChosenInlineResult{ResultID: id, From: &tg.User{ID: user}}}
	}
	u := selection(101, 10)
	if _, err := h.state.persistUpdate(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	for _, next := range []tg.Update{selection(100, 11), u, selection(102, 10), u} {
		if !h.app.handleUpdate(next) {
			t.Fatal(next.UpdateID)
		}
	}
	checkTracks(t, h.state, 2, 2)
	service := h.app.inline
	service.mu.Lock()
	service.resultOrder = append(service.resultOrder, make([]string, maxStoredEntries-len(service.resultOrder))...)
	service.mu.Unlock()
	if _, err := service.storeCandidate(inlineCandidate{UserID: 10}); err != nil {
		t.Fatal(err)
	}
	h.app.handleUpdate(selection(103, 10))
	checkTracks(t, h.state, 2, 2)
	// The pending choice survives a restart, but its presentation does not.
	fresh := newAppWithServices(t.Context(), h.app.bot, h.app.downloader, h.state, h.app.cfg)
	replay, ok, err := h.state.takePersistedUpdate(t.Context(), false)
	if err != nil || !ok || !fresh.handleUpdate(replay) {
		t.Fatal(ok, err)
	}
	checkTracks(t, h.state, 2, 2)
}

func TestDeliveredTracksPartialZIP(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("rejected=", fail), func(t *testing.T) {
			h := newBatchHarness(t)
			file := func(name string) downloadResult {
				path := filepath.Join(t.TempDir(), name)
				if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
				return downloadResult{FilePath: path}
			}
			track := file("one.mp3")
			base := h.app.bot.Client.(handlerClient)
			h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if fail && filepath.Base(r.URL.Path) == "sendDocument" {
					_, _ = io.Copy(io.Discard, r.Body)
					fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"rejected"}`)
					return
				}
				base.handler.ServeHTTP(w, r)
			})}
			_, err := h.app.sendZIPArchives(t.Context(), 10, []downloadResult{track, {Error: "unavailable"}, track, {TooLarge: true}, file("notes.txt")}, "mp3", "en", nil)
			if (err != nil) != fail {
				t.Fatal(err)
			}
			if fail {
				checkTracks(t, h.state, 0, 0)
			} else {
				checkTracks(t, h.state, 2, 0)
			}
		})
	}
}

func TestDeliveredTracksSharedPreparation(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	a.cfg.CacheChatID = -100
	item := pendingURL{URL: "https://youtu.be/11"}
	key := downloadIdentity(item.URL, "mp3", "320")
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	base := a.bot.Client.(handlerClient)
	a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if filepath.Base(r.URL.Path) == "sendAudio" && r.FormValue("chat_id") == "-100" {
			<-release
		}
		base.handler.ServeHTTP(w, r)
	})}
	send := func(ctx context.Context, id int64) error {
		_, entry, _, err := a.tryCachedDownload(ctx, id, item, "mp3", "320", "en", nil)
		if err == nil && entry == nil {
			return errors.New("not delivered")
		}
		return err
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var done [3]chan error
	for i := range done {
		done[i] = make(chan error, 1)
		work := t.Context()
		if i == 0 {
			work = ctx
		}
		go func() { done[i] <- send(work, int64(10+i)) }()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		a.flights.mu.Lock()
		call := a.flights.m[key]
		joined := call != nil && call.refs == 3
		a.flights.mu.Unlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("flight did not join")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done[0]; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	unblock()
	for _, ch := range done[1:] {
		if err := <-ch; err != nil {
			t.Fatal(err)
		}
	}
	checkTracks(t, h.state, 2, 0)
	if entry, err := a.ensureCachedAudio(t.Context(), item, "mp3", "320", nil); err != nil || entry.staged {
		t.Fatal(entry, err)
	}
	if err := send(t.Context(), 13); err != nil {
		t.Fatal(err)
	}
	checkTracks(t, h.state, 3, 1)
	if n := h.count("sendAudio", h.snapshot()); n != 4 {
		t.Fatalf("expected one upload and three sends, got %d", n)
	}
}

func TestDeliveredTracksDiagnostic(t *testing.T) {
	h := newBatchHarness(t)
	h.app.runDownloadTrace(10, 10, "https://youtu.be/11", true)
	calls := h.snapshot()
	if h.count("sendAudio", calls) != 1 || h.count("sendDocument", calls) != 1 {
		t.Fatal("expected audio and report")
	}
	checkTracks(t, h.state, 1, 0)
}
