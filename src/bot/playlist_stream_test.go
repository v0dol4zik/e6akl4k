package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestShortPlaylistStreamEligibility(t *testing.T) {
	a := &app{}
	p := pendingURL{RangeStart: 2, RangeEnd: 4, Preview: mediaPreview{IsPlaylist: true, TrackCount: 4, PlaylistSnapshot: []playlistTrack{{ID: "a"}, {ID: "a"}, {ID: "b"}, {ID: "c"}}}}
	if a.streamablePlaylist(p) {
		t.Fatal("short album was split by default")
	}
	a.cfg.ShortPlaylistStream = true
	if !a.streamablePlaylist(p) {
		t.Fatal("repeated position outside selected range blocked streaming")
	}
	p.Delivery = "zip"
	if a.streamablePlaylist(p) {
		t.Fatal("zip split")
	}
	p.Delivery = ""
	p.RangeStart = 1
	if a.streamablePlaylist(p) {
		t.Fatal("repeated video split")
	}
	p.Preview.PlaylistSnapshot = nil
	if a.streamablePlaylist(p) {
		t.Fatal("native playlist split")
	}
	p.Preview.Extractor = tracklistExtractor
	if !a.streamablePlaylist(p) {
		t.Fatal("searched playlist not eligible")
	}
	p.RangeEnd = 2
	if a.streamablePlaylist(p) {
		t.Fatal("pair split")
	}
	p.Preview.TrackCount = 11
	p.RangeEnd = 11
	a.cfg.ShortPlaylistStream = false
	if !a.streamablePlaylist(p) {
		t.Fatal("long playlist no longer streams")
	}
}

func TestShortPlaylistDeliversPairBeforeThirdDownload(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	a.cfg.ShortPlaylistStream = true
	a.cfg.YouTubeSingleExtract = true
	bin, dir := blockingMediaTool(t, false)
	a.downloader.bin = bin
	ids := []string{"aaaaaaaaaaa", "bbbbbbbbbbb", "ccccccccccc"}
	pending := pendingURL{RangeStart: 2, RangeEnd: 4, Preview: mediaPreview{IsPlaylist: true, TrackCount: 4, PlaylistSnapshot: []playlistTrack{{ID: "xxxxxxxxxxx"}}}}
	for _, id := range ids {
		pending.Preview.PlaylistSnapshot = append(pending.Preview.PlaylistSnapshot, playlistTrack{ID: id, Title: id, Seconds: 180})
	}
	pair := make(chan string, 1)
	a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch filepath.Base(r.URL.Path) {
		case "sendMediaGroup":
			pair <- r.FormValue("media")
			fmt.Fprint(w, `{"ok":true,"result":[{"message_id":1,"audio":{"file_id":"a"}},{"message_id":2,"audio":{"file_id":"b"}}]}`)
		case "sendAudio":
			if got := r.FormValue("title"); got != ids[2] {
				t.Errorf("last title=%q", got)
			}
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":3,"audio":{"file_id":"c"}}}`)
		default:
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":42}}`)
		}
	})}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	releaseMarker(t, dir, ids[0])
	releaseMarker(t, dir, ids[1])
	done := make(chan error, 1)
	go func() {
		report, err := a.downloadAndSendPlaylistBatches(ctx, 10, pending, "mp3", "best", "en", nil, nil)
		if err == nil && (report.Delivered != 3 || report.Failed != 0) {
			err = fmt.Errorf("report=%+v", report)
		}
		done <- err
	}()
	select {
	case raw := <-pair:
		var media []struct{ Title string }
		if err := json.Unmarshal([]byte(raw), &media); err != nil || len(media) != 2 || media[0].Title != ids[0] || media[1].Title != ids[1] {
			t.Fatalf("bad first album: %q", raw)
		}
	case err := <-done:
		t.Fatalf("finished without first group: %v", err)
	case <-ctx.Done():
		t.Fatal("album waited for third download")
	}
	waitMarker(t, dir, ids[2])
	releaseMarker(t, dir, ids[2])
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if calls := strings.Fields(string(mustReadFile(t, filepath.Join(dir, "calls.log")))); len(calls) != 3 {
		t.Fatal(calls)
	}
	if entries, err := os.ReadDir(a.downloader.downloadDir); err != nil || len(entries) != 0 {
		t.Fatalf("leaked sessions: %v %v", entries, err)
	}
}
