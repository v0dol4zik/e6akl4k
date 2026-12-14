package main

import (
	"context"
	"errors"
	"fmt"
	"musicbot/src/internal/queue"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDiskMixedSnapshotReservesOnlyForMisses(t *testing.T) {
	for _, headroom := range []int64{128 << 10, -1} {
		t.Run(fmt.Sprint(headroom), func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			bin, state := blockingMediaTool(t, false)
			a.downloader.bin = bin
			a.cfg.YouTubeSingleExtract = true
			base := a.bot.Client.(handlerClient)
			a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
					if err := r.ParseMultipartForm(1 << 20); err != nil {
						t.Error(err)
					}
				}
				base.handler.ServeHTTP(w, r)
			})}
			a.disk = newDiskBudget(func() (int64, error) { return reviewDiskFloor + headroom, nil }, reviewDiskFloor)
			a.disk.timeout = 0
			const miss = "missing0000"
			releaseMarker(t, state, miss)
			pending := pendingURL{URL: reviewPlaylistURL, Delivery: "individual"}
			count := playlistZIPThreshold + 1
			pending.Preview = mediaPreview{IsPlaylist: true, TrackCount: count}
			var want []string
			for i := range count {
				id, seconds := fmt.Sprintf("cached%05d", i), 300
				if i == 2 {
					id, seconds = miss, 1
					if headroom > 0 {
						want = append(want, id)
					}
				} else {
					cacheTrack(t, h.state, id, id)
					want = append(want, id)
				}
				pending.Preview.PlaylistSnapshot = append(pending.Preview.PlaylistSnapshot, playlistTrack{ID: id, Title: id, Seconds: seconds})
			}
			report, err := a.downloadAndSendPlaylistBatches(t.Context(), 10, pending, "mp3", "320", "en", nil, nil)
			if headroom > 0 && err != nil || headroom < 0 && !errors.Is(err, errDiskFull) {
				t.Fatalf("headroom=%d: report=%+v err=%v", headroom, report, err)
			}
			var titles []string
			for _, call := range h.snapshot() {
				if call.method == "sendAudio" {
					titles = append(titles, call.form.Get("title"))
				}
			}
			if report.Delivered != len(want) || !slices.Equal(titles, want) {
				t.Fatalf("delivered=%d titles=%q, want %q", report.Delivered, titles, want)
			}
			calls, _ := os.ReadFile(filepath.Join(state, "calls.log"))
			if headroom > 0 && string(calls) != "download:"+miss+"\n" || headroom < 0 && len(calls) != 0 {
				t.Fatalf("unexpected source work: %q", calls)
			}
		})
	}
}

func TestDiskSharedBatchesReserveOnce(t *testing.T) {
	h := newBatchHarness(t)
	bin, state := blockingMediaTool(t, false)
	a := h.app
	a.downloader.bin = bin
	// One 1s MP3 128 writer fits, two estimates do not.
	a.disk = newDiskBudget(func() (int64, error) { return reviewDiskFloor + 40<<10, nil }, reviewDiskFloor)
	a.disk.timeout = 0
	const id = "aaaaaaaaaaa"
	item := diskReviewSingle(id, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	var work sync.WaitGroup
	defer func() { cancel(); work.Wait() }()
	done := make(chan error, 2)
	run := func() {
		results, err := a.downloadBatch(ctx, 10, pendingURL{Batch: []string{item.URL}, BatchPreviews: []mediaPreview{item.Preview}}, "mp3", "128", "en", nil, nil)
		if err == nil && results.Delivered != 1 {
			err = fmt.Errorf("delivered %d of 1", results.Delivered)
		}
		done <- err
	}
	work.Go(run)
	waitMarker(t, state, id)
	work.Go(run)
	waitReviewStage(t, ctx, "two batches to join one writing source", func() bool {
		select {
		case err := <-done:
			t.Fatalf("recipient rejected before the shared source finished: %v", err)
		default:
		}
		a.sourceFlights.mu.Lock()
		defer a.sourceFlights.mu.Unlock()
		call := a.sourceFlights.calls[downloadIdentity(item.URL, "mp3", "128")]
		return call != nil && call.refs == 2
	})
	releaseMarker(t, state, id)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(state, "calls.log")); err != nil || string(raw) != "download:"+id+"\n" {
		t.Fatalf("shared work ran twice: %q, err=%v", raw, err)
	}
}

func TestDiskStaleFallbackRequiresDefinitiveRejectionAndSpace(t *testing.T) {
	for _, tc := range []struct {
		name       string
		code       int
		headroom   int64
		wantSent   int
		wantDenied bool
	}{
		{"definitive_no_room", 400, -1, 0, true},
		{"definitive_room", 400, 32 << 20, 1, false},
		{"ambiguous_room", 500, 32 << 20, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			a.cfg.BatchStreamResults = true
			a.disk = newDiskBudget(func() (int64, error) { return reviewDiskFloor + tc.headroom, nil }, reviewDiskFloor)
			a.disk.timeout = 0
			bin, started := diskReviewYTDLP(t, "mp3", `printf audio > "$path"`)
			a.downloader.bin = bin
			a.cfg.YouTubeSingleExtract = true
			const id = "aaaaaaaaaaa"
			cacheTrack(t, h.state, id, id)
			item := diskReviewSingle(id, 1)
			var attempts int
			base := a.bot.Client.(handlerClient)
			a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) == "sendAudio" && r.FormValue("audio") == "cached-file" {
					attempts++
					fmt.Fprintf(w, `{"ok":false,"error_code":%d,"description":"wrong file identifier"}`, tc.code)
					return
				}
				base.handler.ServeHTTP(w, r)
			})}
			report, err := a.downloadBatch(t.Context(), 10, pendingURL{Batch: []string{item.URL}, BatchPreviews: []mediaPreview{item.Preview}}, "mp3", "320", "en", nil, nil)
			checkTracks(t, h.state, tc.wantSent, 0)
			_, statErr := os.Stat(started)
			if attempts != 1 || report.Delivered != tc.wantSent || (statErr == nil) != (tc.wantSent == 1) || errors.Is(err, errDiskFull) != tc.wantDenied {
				t.Fatalf("cached attempts=%d delivered=%d fallback started=%t err=%v; want one cache attempt, sent=%d disk denied=%t", attempts, report.Delivered, statErr == nil, err, tc.wantSent, tc.wantDenied)
			}
		})
	}
}

func TestDiskStaleFallbackKeepsLaterCacheHits(t *testing.T) {
	for _, tc := range []struct {
		name          string
		count         int
		stream, mixed bool
	}{
		{"stream", 3, true, false},
		{"snapshot", playlistBatchTracks + 1, false, false},
		{"mixed_stream", 6, true, true},
		{"mixed_snapshot", playlistBatchTracks + 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			a.cfg.BatchStreamResults = true
			a.cfg.YouTubeSingleExtract = true
			bin, marker := diskReviewYTDLP(t, "mp3", `printf audio > "$path"`)
			a.downloader.bin = bin
			a.disk = newDiskBudget(func() (int64, error) { return reviewDiskFloor - 1, nil }, reviewDiskFloor)
			a.disk.timeout = 0
			pending := pendingURL{URL: reviewPlaylistURL, Delivery: "individual"}
			pending.Preview = mediaPreview{IsPlaylist: true, TrackCount: tc.count}
			var want, stale []string
			for i := range tc.count {
				id := fmt.Sprintf("clip%07d", i)
				if tc.stream {
					item := diskReviewSingle(id, 1)
					pending.Batch = append(pending.Batch, item.URL)
					pending.BatchPreviews = append(pending.BatchPreviews, item.Preview)
				} else {
					pending.Preview.PlaylistSnapshot = append(pending.Preview.PlaylistSnapshot, playlistTrack{ID: id, Title: id, Seconds: 1})
				}
				if tc.mixed && i == 2 {
					continue
				} // Uncached track also needs a grant.
				cacheTrack(t, h.state, id, id)
				if i == 1 || tc.mixed && i == tc.count-2 {
					stale = append(stale, id)
				} else {
					want = append(want, id)
				}
			}
			var sent, rejected []string
			base := a.bot.Client.(handlerClient)
			a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) == "sendAudio" {
					title := r.FormValue("title")
					if slices.Contains(stale, title) {
						rejected = append(rejected, title)
						fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"wrong file identifier"}`)
						return
					}
					sent = append(sent, title)
				}
				base.handler.ServeHTTP(w, r)
			})}
			var report deliveryReport
			var err error
			if tc.stream {
				report, err = a.downloadBatch(t.Context(), 10, pending, "mp3", "320", "en", nil, nil)
			} else {
				report, err = a.downloadAndSendPlaylistBatches(t.Context(), 10, pending, "mp3", "320", "en", nil, nil)
			}
			if !slices.Equal(rejected, stale) || regularFileExists(marker) {
				t.Errorf("stale attempts=%q want %q, fallback wrote=%t", rejected, stale, regularFileExists(marker))
			}
			if !errors.Is(err, errDiskFull) || report.Interrupted || report.Delivered != len(want) || report.Failed != tc.count-len(want) || !slices.Equal(sent, want) {
				t.Fatalf("sent=%q report=%+v err=%v; want %q and disk shortage", sent, report, err, want)
			}
		})
	}
}

func TestDiskOversizedPreviewPrefersUsableCache(t *testing.T) {
	for _, mode := range []string{"stream", "snapshot", "short_cached", "short_mixed"} {
		t.Run(mode, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			a.cfg.BatchStreamResults = true
			a.cfg.YouTubeSingleExtract = true
			a.disk = newDiskBudget(func() (int64, error) {
				if mode != "short_mixed" {
					t.Error("cache hits and oversized tracks must not reserve disk")
				}
				return reviewDiskFloor - 1, nil
			}, reviewDiskFloor)
			a.disk.timeout = 0
			const hit, miss = "aaaaaaaaaaa", "bbbbbbbbbbb"
			cacheTrack(t, h.state, hit, hit)
			seconds := a.downloader.maxDurationFor("mp3", "320") + 1
			tracks := []playlistTrack{{ID: hit, Title: hit, Seconds: seconds}, {ID: miss, Title: miss, Seconds: seconds}}
			// Only the selected positions need to be covered by the snapshot.
			pending := pendingURL{ChatID: 10, UserID: 10, URL: reviewPlaylistURL, Delivery: "individual", RangeEnd: 2,
				Preview: mediaPreview{IsPlaylist: true, TrackCount: 100, PlaylistSnapshot: tracks}}
			var report deliveryReport
			var err error
			switch mode {
			case "stream":
				report, err = a.streamBatch(t.Context(), 10, []pendingURL{tracks[0].item(true), tracks[1].item(true)}, "mp3", "320", "en", nil)
			case "snapshot":
				report, err = a.downloadAndSendPlaylistBatches(t.Context(), 10, pending, "mp3", "320", "en", nil, nil)
			default:
				pending.RangeEnd = 1
				status := "delivered"
				if mode == "short_mixed" {
					pending.RangeEnd = 2
					tracks[1].Seconds = 1
					status = "partial"
				}
				key, err := a.storeURL(pending)
				if err != nil {
					t.Fatal(err)
				}
				a.startDownload(10, 10, key, "mp3", "320", "en", nil)
				calls := checkDownloadOutcome(t, h, status, 1)
				if h.count("sendAudio", calls) != 1 || mode == "short_mixed" && !h.hasText(calls, "the server ran short of free disk space. tracks sent: 1. try downloading the rest later.") {
					t.Fatalf("unexpected calls: %+v", calls)
				}
				return
			}
			if err != nil || report.Delivered != 1 || report.Failed != 1 || len(report.TooLarge) != 1 || report.TooLarge[0].Title != miss || h.count("sendAudio", h.snapshot()) != 1 {
				t.Fatalf("report=%+v err=%v", report, err)
			}
		})
	}
}

// Each C is a cached search result; each D needs a download below the floor.
func searchedDiskFixture(t *testing.T, positions string) (*batchHarness, pendingURL, []string, string) {
	t.Helper()
	h := newBatchHarness(t)
	bin, queries := fakeSearchYTDLP(t)
	marker := bin + ".started"
	// Record media transfers separately from searches, even if cleanup removes the session.
	wrapper := bin + ".watch"
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in *" --paths "*) touch %q ;; esac
exec %q "$@"
`, marker, bin)
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Errorf("unexpected download below floor: %v", err)
		}
	})
	h.app.downloader.bin = wrapper
	h.app.cfg.YouTubeSingleExtract = true
	h.app.disk = newDiskBudget(func() (int64, error) { return reviewDiskFloor - 1, nil }, reviewDiskFloor)
	h.app.disk.timeout = 0
	p := pendingURL{ChatID: 10, UserID: 10, Delivery: "individual", Preview: mediaPreview{IsPlaylist: true, TrackCount: len(positions), Extractor: tracklistExtractor}}
	var want []string
	for i, kind := range positions {
		id := fmt.Sprintf("clip%07d", i)
		p.Preview.Tracks = append(p.Preview.Tracks, exportTrack{Title: id, Seconds: 200})
		if kind == 'C' {
			cacheTrack(t, h.state, id, id)
			want = append(want, id)
		}
	}
	return h, p, want, queries
}

func TestDiskSearchedPartRefusal(t *testing.T) {
	deniedPart := strings.Repeat("D", playlistBatchTracks)
	for _, positions := range []string{"C", "DC", deniedPart + "C", deniedPart + deniedPart + "CC", deniedPart + "D", "CDCDDC"} {
		t.Run(positions, func(t *testing.T) {
			h, p, want, queries := searchedDiskFixture(t, positions)
			report, err := h.app.downloadAndSendPlaylistBatches(t.Context(), 10, p, "mp3", "320", "en", nil, nil)
			var sent []string
			for _, call := range h.snapshot() {
				if call.method == "sendAudio" {
					sent = append(sent, call.form.Get("title"))
				}
			}
			denied := strings.Count(positions, "D")
			var wantErr error
			if denied > 0 {
				wantErr = errDiskFull
			}
			raw, readErr := os.ReadFile(queries)
			if readErr != nil || len(strings.Fields(string(raw))) != len(positions) || !slices.Equal(sent, want) || report.Delivered != len(want) || report.Failed != denied || report.Interrupted || !errors.Is(err, wantErr) {
				t.Fatalf("report=%+v err=%v sent=%q searches=%q (%v); want %q failed=%d err=%v", report, err, sent, raw, readErr, want, denied, wantErr)
			}
		})
	}
}

func TestDiskSearchedOutcome(t *testing.T) {
	for _, tc := range []struct {
		positions, status, notice string
		confirmed                 int
	}{
		{"DCC", "cancelled", "", 1},
		{"DC", "partial", "the server ran short of free disk space. tracks sent: 1. try downloading the rest later.", 1},
		{"DD", "delivery_failed", "the server does not have enough free disk space for this download. try again later.", 0},
	} {
		t.Run(tc.status, func(t *testing.T) {
			h, p, _, _ := searchedDiskFixture(t, tc.positions)
			if tc.status == "cancelled" {
				h.onSendAudio = func() { h.app.cancelActiveDownload(activeCancelButton(t, h)) }
			}
			key, err := h.app.storeURL(p)
			if err != nil {
				t.Fatal(err)
			}
			h.app.startDownload(10, 10, key, "mp3", "320", "en", nil)
			calls := checkDownloadOutcome(t, h, tc.status, tc.confirmed)
			if h.count("sendAudio", calls) != tc.confirmed || tc.notice != "" && !h.hasText(calls, tc.notice) {
				t.Fatalf("unexpected calls: %+v", calls)
			}
			for _, call := range calls {
				if strings.HasPrefix(call.text, "done! sent:") || tc.status == "cancelled" && strings.Contains(call.text, "disk space") {
					t.Errorf("unexpected feedback: %s", call.text)
				}
			}
		})
	}
}

func TestDiskSearchedZIPFailuresStayFatal(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"disk", errDiskFull}, {"archive_queue", queue.ErrFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			a.downloader.bin, _ = fakeSearchYTDLP(t)
			a.archives = queue.NewGate(1, 0)
			_, release, err := a.archives.Acquire(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			free := int64(reviewDiskFloor + 64<<20)
			if tc.want == errDiskFull {
				free = reviewDiskFloor - 1
			}
			a.disk = newDiskBudget(func() (int64, error) { return free, nil }, reviewDiskFloor)
			a.disk.timeout = 0
			p := pendingURL{Delivery: "zip", Preview: mediaPreview{IsPlaylist: true, TrackCount: 1, Extractor: tracklistExtractor, Tracks: []exportTrack{{Title: "clip0000000", Seconds: 200}}}}
			report, err := a.downloadAndSendPlaylistZIPs(t.Context(), 10, p, "mp3", "320", "en", nil)
			if !errors.Is(err, tc.want) || report.Delivered != 0 || report.Interrupted || len(h.snapshot()) != 0 {
				t.Fatalf("report=%+v err=%v want %v", report, err, tc.want)
			}
			if left, err := os.ReadDir(a.downloader.downloadDir); err != nil || len(left) != 0 || diskLeaseCount(a.disk) != 0 {
				t.Fatalf("sessions=%v leases=%d err=%v", left, diskLeaseCount(a.disk), err)
			}
		})
	}
}
