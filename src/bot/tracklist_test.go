package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"testing/synctest"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
)

func TestPastedTracklist(t *testing.T) {
	got := pastedTracklist("1. Daft Punk - One More Time\n2) Air — Playground Love\n\n  Justice – D.A.N.C.E  \nA — B - C\nJust A Title")
	want := []exportTrack{
		{Artist: "Daft Punk", Title: "One More Time"},
		{Artist: "Air", Title: "Playground Love"},
		{Artist: "Justice", Title: "D.A.N.C.E"},
		{Artist: "A", Title: "B - C"},
		{Title: "Just A Title"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tracks=%#v", got)
	}
	for _, text := range []string{
		"Daft Punk — Get Lucky",
		"привет\nкак скачать плейлист?",
		"Artist - Title\nsome words\nmore words\nand more",
		"- Title\nArtist -\n - ",
	} {
		if tracks := pastedTracklist(text); tracks != nil {
			t.Errorf("%q is not a tracklist: %#v", text, tracks)
		}
	}
}

func TestPastedTracklistOffersRangesWithoutExport(t *testing.T) {
	telegram := &exportTelegram{}
	application := newExportTestApp(t, telegram)
	application.cfg.MaxPlaylistTracks = maxPlaylistTracks
	application.presentPastedTracklist(musicLinkMessage("A - 1\nB - 2"), []exportTrack{{Artist: "A", Title: "1"}, {Artist: "B", Title: "2"}}, "en")
	calls := telegram.snapshot()
	if len(calls) != 1 || calls[0].method != "sendMessage" {
		t.Fatalf("calls=%#v", calls)
	}
	text, markup := calls[0].text, calls[0].markup
	if !strings.Contains(text, locale.Text("pasted_tracklist_title", "en")) || !strings.Contains(text, locale.Text("pasted_tracklist", "en")) || !strings.Contains(text, locale.Text("preview_tracks", "en", "count", "2")) {
		t.Fatalf("text=%q", text)
	}
	if !strings.Contains(markup, `"range:all:`) || !strings.Contains(markup, `"cancel:`) || strings.Contains(markup, `"export:`) || strings.Contains(markup, `"cover:`) {
		t.Fatalf("markup=%s", markup)
	}
	key := strings.SplitN(strings.SplitN(markup, `"range:all:`, 2)[1], `"`, 2)[0]
	pending, ok := application.getURL(key, 10, 10)
	if !ok || !searchedTracklist(pending.Preview) || pending.URL != "" || !batchedPlaylistDelivery(pending, "flac", "best") {
		t.Fatalf("pending=%#v ok=%v", pending, ok)
	}
}

// fakeSearchYTDLP writes a fake yt-dlp that answers a YouTube search with one video named after
// the query (nothing for a query with "Missing"), and probes and downloads single videos. Every
// search query is appended to the returned log.
func fakeSearchYTDLP(t *testing.T) (bin, queries string) {
	t.Helper()
	directory := t.TempDir()
	queries = filepath.Join(directory, "queries.log")
	bin = filepath.Join(directory, "fake-yt-dlp")
	script := `#!/bin/sh
for last do :; done
case "$last" in
  ytsearch*)
    query="${last#*:}"
    printf '%s\n' "$query" >> ` + queries + `
    case "$query" in *Missing*) printf '%s' '{"_type":"playlist","entries":[]}' ; exit 0 ;; esac
    id=$(printf '%s' "$query" | tr -cd 'A-Za-z0-9')
    printf '{"_type":"playlist","entries":[{"id":"%s","title":"%s","channel":"Chan","duration":200,"url":"https://www.youtube.com/watch?v=%s"}]}' "$id" "$query" "$id"
    exit 0 ;;
esac
id="${last##*=}"
case " $* " in
  *" --simulate "*) printf '{"id":"%s","title":"Video %s","uploader":"Chan","duration":200,"extractor":"youtube"}' "$id" "$id" ; exit 0 ;;
esac
dir=''; manifest=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --paths) dir="$2"; shift 2 ;;
    --print-to-file)
      case "$2" in after_move:*) manifest="$3" ;; esac
      shift 3 ;;
    *) shift ;;
  esac
done
path="$dir/$id.mp3"
printf 'audio %s' "$id" > "$path"
printf '{"id":"%s","title":"Video %s","uploader":"Chan","duration":200,"filepath":"%s","ext":"mp3","extractor":"youtube"}\n' "$id" "$id" "$path" >> "$manifest"
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, queries
}

func TestTracklistStopsOnDownloadQueueRejection(t *testing.T) {
	tracks := make([]exportTrack, 35)
	for i := range tracks {
		tracks[i] = exportTrack{Artist: "Andy", Title: fmt.Sprintf("T%06d", i)}
	}
	pending := pendingURL{Delivery: "individual", Preview: mediaPreview{IsPlaylist: true, TrackCount: len(tracks), Tracks: tracks, Extractor: tracklistExtractor}}
	for _, tc := range []struct{ workers, cached int }{
		{1, 0}, {2, 0}, {1, firstPlaylistGroup},
	} {
		t.Run(fmt.Sprintf("workers=%d/cached=%d", tc.workers, tc.cached), func(t *testing.T) {
			h := newBatchHarness(t)
			bin, queries := fakeSearchYTDLP(t)
			h.app.downloader.bin = bin
			for _, track := range tracks[:tc.cached] {
				cacheTrack(t, h.state, track.Artist+track.Title, track.Title)
			}
			h.app.cfg.DownloadWorkers = tc.workers
			h.app.downloads = queue.NewGate(tc.workers, 0)
			for range tc.workers {
				_, release, err := h.app.downloads.Acquire(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}

			report, err := h.app.downloadAndSendPlaylistBatches(t.Context(), 10, pending, "mp3", "320", "en", nil, nil)
			if !errors.Is(err, queue.ErrFull) || report.Delivered != tc.cached || report.Failed != 0 {
				t.Errorf("report=%+v err=%v", report, err)
			}
			if calls := h.snapshot(); h.count("sendMessage", calls) != 0 || h.count("sendAudio", calls) != tc.cached {
				t.Errorf("unexpected Telegram calls: %+v", calls)
			}
			if got := h.counter(t, "queue_rejected"); got != 1 {
				t.Errorf("queue_rejected=%d, want 1", got)
			}
			logged, err := os.ReadFile(queries)
			if err != nil {
				t.Fatal(err)
			}
			// Other workers may already be searching when the first download is rejected.
			if got := bytes.Count(logged, []byte("\n")); got <= tc.cached || got > tc.cached+tc.workers {
				t.Errorf("unexpected searches: %q", logged)
			}
		})
	}
}

// Hold a shared search until the test releases its result. The tracklist
// joins this flight just as it would join another request's ongoing search.
func holdTracklistLookup(t *testing.T, a *app, title string) chan struct{} {
	t.Helper()
	release := make(chan struct{})
	go func() {
		_, _ = a.searches.flights.doContext(t.Context(), searchKey(title), func(context.Context) (searchResult, error) {
			<-release
			return searchResult{cached: true, page: searchPage{videos: []searchVideo{{id: title, title: title}}}}, nil
		})
	}()
	synctest.Wait()
	return release
}

func TestTracklistRejectionStopsOtherWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newBatchHarness(t)
		a, ctx := h.app, t.Context()
		a.cfg.DownloadWorkers = 2
		a.downloads = queue.NewGate(2, 0)
		for range 2 {
			_, release, err := a.downloads.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
		}
		tracks := make([]exportTrack, 35)
		for i := range tracks {
			id := fmt.Sprintf("clip%07d", i+1)
			tracks[i].Title = id
			a.searches.put(searchKey(id), searchPage{videos: []searchVideo{{id: id, title: id}}})
			if i != 2 {
				cacheTrack(t, h.state, id, id)
			}
		}
		third := holdTracklistLookup(t, a, tracks[2].Title)
		fourth := holdTracklistLookup(t, a, tracks[3].Title)
		send := make(chan struct{})
		h.onSendAudio = func() { <-send }
		p := pendingURL{Delivery: "individual", Preview: mediaPreview{IsPlaylist: true, TrackCount: len(tracks), Tracks: tracks, Extractor: tracklistExtractor}}
		reporter := &statusReporter{ctx: ctx, updates: make(chan string, len(tracks))}
		var report deliveryReport
		var err error
		go func() {
			report, err = a.downloadAndSendPlaylistBatches(ctx, 10, p, "mp3", "320", "en", nil, reporter)
		}()
		synctest.Wait()
		close(third) // The first uncached track cannot enter the download queue.
		synctest.Wait()
		if got := h.counter(t, "queue_rejected"); got != 1 {
			t.Errorf("queue_rejected=%d, want 1", got)
		}
		close(fourth) // A cache hit must not let this worker start position 5.
		synctest.Wait()
		if got := len(reporter.updates); got != 4 {
			t.Errorf("started %d track searches during blocked delivery, want 4", got)
		}
		close(send)
		synctest.Wait()
		if !errors.Is(err, queue.ErrFull) || report.Delivered != 2 || report.Failed != 0 || h.count("sendAudio", h.snapshot()) != 2 {
			t.Fatalf("report=%+v err=%v", report, err)
		}
	})
}

func TestTracklistLookupRejectionAllowsRetry(t *testing.T) {
	h := newBatchHarness(t)
	h.app.downloader.bin, _ = fakeSearchYTDLP(t)
	tracks := []exportTrack{{Title: "First"}, {Title: "Second"}}
	key, err := h.app.storeURL(pendingURL{ChatID: 10, UserID: 10, Delivery: "zip", Preview: mediaPreview{IsPlaylist: true, TrackCount: len(tracks), Tracks: tracks, Extractor: tracklistExtractor}})
	if err != nil {
		t.Fatal(err)
	}
	h.app.lookups = queue.NewGate(1, 0)
	_, release, err := h.app.lookups.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	data := "dl:mp3:320:" + key
	h.app.handleCallback(batchCallback(data))
	release()
	calls := h.snapshot()
	if got := h.counter(t, "queue_rejected"); got != 1 {
		t.Errorf("queue_rejected=%d, want 1", got)
	}
	if len(calls) == 0 || h.count("sendMessage", calls) != 0 || h.count("sendDocument", calls) != 0 {
		t.Fatalf("unexpected Telegram calls: %+v", calls)
	}
	last := calls[len(calls)-1]
	if last.text != locale.Text("queue_full", "en") || !strings.Contains(last.markup, data) {
		t.Fatalf("missing retry keyboard: %+v", last)
	}

	h.app.handleCallback(batchCallback(data))
	if calls := h.snapshot(); h.count("sendDocument", calls) != 1 {
		t.Fatalf("retry failed: %+v", calls)
	}
}

func TestSearchedTracklistDownloadsEveryFoundTrack(t *testing.T) {
	bin, queries := fakeSearchYTDLP(t)
	telegram := &exportTelegram{}
	application := newExportTestApp(t, telegram)
	downloadDir := t.TempDir()
	application.downloader = &downloader{downloadDir: downloadDir, bin: bin, maxFileSize: maxFileSize, maxPlaylistTracks: maxPlaylistTracks}
	application.cfg.MaxFileSize, application.cfg.MaxPlaylistTracks = maxFileSize, maxPlaylistTracks
	tracks := []exportTrack{
		{Artist: "Daft Punk", Title: "One More Time", Seconds: 320},
		{Artist: "Missing", Title: "Nowhere"},
		{Artist: "Air", Title: "Playground Love"},
		{Title: "Only Title"},
	}
	pending := pendingURL{ChatID: 10, UserID: 10, Delivery: "zip", Preview: mediaPreview{IsPlaylist: true, TrackCount: len(tracks), Tracks: tracks, Extractor: tracklistExtractor}}
	report, err := application.downloadAndSendPlaylistZIPs(context.Background(), 10, pending, "mp3", "320", "en", nil)
	if err != nil || report.Delivered != 3 || report.Failed != 1 {
		t.Fatalf("report=%#v err=%v", report, err)
	}
	logged, err := os.ReadFile(queries)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"Daft Punk One More Time", "Air Playground Love", "Only Title"} {
		if !strings.Contains(string(logged), query+"\n") {
			t.Fatalf("query %q was not searched: %q", query, logged)
		}
	}
	var archive []byte
	var summary string
	for _, call := range telegram.snapshot() {
		switch call.method {
		case "sendDocument":
			archive = []byte(call.file)
		case "sendMessage":
			summary = call.text
		}
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	var contents []string
	for _, file := range reader.File {
		entry, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		var data bytes.Buffer
		_, _ = data.ReadFrom(entry)
		entry.Close()
		contents = append(contents, data.String())
	}
	sort.Strings(contents)
	if want := []string{"audio AirPlaygroundLove", "audio DaftPunkOneMoreTime", "audio OnlyTitle"}; !reflect.DeepEqual(contents, want) {
		t.Fatalf("archive=%q", contents)
	}
	if !strings.Contains(summary, "3/4") {
		t.Fatalf("summary=%q", summary)
	}
	if left, err := os.ReadDir(downloadDir); err != nil || len(left) != 0 {
		t.Fatalf("sessions left on disk: %v %v", left, err)
	}
}
