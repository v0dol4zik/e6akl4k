package main

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestPlaylistZIPUsesSavedSnapshot(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%t", resume), func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			info := mediaInfo{Type: "playlist", ID: "PL3", Title: "Album"}
			var want []string
			for i := range 11 {
				id := fmt.Sprintf("original%03d", i%10) // Repeat position 1 at position 11.
				info.Entries = append(info.Entries, &mediaInfo{ID: id, Title: id, Duration: 120})
				want = append(want, "audio "+id)
			}
			data, err := json.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(t.TempDir(), "preview")
			if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s' '"+string(data)+"'\n"), 0700); err != nil {
				t.Fatal(err)
			}
			a.downloader.bin = bin
			a.handleMessage(batchMessage("https://www.youtube.com/playlist?list=PL3"))
			key := h.pendingKey(t)
			a.handleCallback(batchCallback("dl:mp3:320:" + key))
			h.deliveryPrompt(t, h.snapshot())
			p, ok := a.getURL(key, 10, 10)
			if !ok || len(p.Preview.PlaylistSnapshot) != len(want) {
				t.Fatal("incomplete preview", p.Preview.PlaylistSnapshot)
			}
			for i, entry := range p.Preview.PlaylistSnapshot {
				if entry.ID != info.Entries[i].ID {
					t.Fatalf("snapshot position %d: got %q, want %q", i+1, entry.ID, info.Entries[i].ID)
				}
			}

			ctx := t.Context()
			u := tgbotapi.Update{UpdateID: 10, CallbackQuery: batchCallback("delivery:zip:mp3:320:" + key)}
			if inserted, err := h.state.persistUpdate(ctx, u); err != nil || !inserted {
				t.Fatal(inserted, err)
			}
			u, ok, err = h.state.takePersistedUpdate(ctx, false)
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			if resume {
				p.Delivery = "zip"
				r := &deliveryReceipt{id: u.UpdateID, store: h.state, Pending: p, Format: "mp3", Quality: "320", Confirmed: map[int]bool{1: true}}
				if err := r.save(); err != nil {
					t.Fatal(err)
				}
				if err := h.state.restorePersistedUpdates(ctx); err != nil {
					t.Fatal(err)
				}
				u, ok, err = h.state.takePersistedUpdate(ctx, false)
				if err != nil || !ok {
					t.Fatal(ok, err)
				}
				a = newAppWithServices(ctx, a.bot, a.downloader, h.state, a.cfg)
				want = want[1:]
			}
			checkSnapshotZIP(t, h, len(info.Entries), want, 1, func() {
				if !a.handleUpdate(u) {
					t.Fatal("failed to process ZIP selection")
				}
			})
		})
	}
}

func TestPlaylistZIPSnapshotRange(t *testing.T) {
	limit := playlistZIPBatchSize("mp3", "320")
	for _, tc := range []struct {
		name                       string
		start, end, missing, parts int
	}{
		{"offset and unavailable", 3, 14, 5, 1},
		{"one full batch", 1, limit, 0, 1},
		{"next batch", 1, limit + 1, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			const url = "https://youtube.com/playlist?list=PL3"
			info := &mediaInfo{Type: "playlist"}
			var want []string
			for pos := 1; pos <= tc.end; pos++ {
				id := fmt.Sprintf("original%03d", pos)
				if pos == tc.missing {
					info.Entries = append(info.Entries, nil)
					continue
				}
				info.Entries = append(info.Entries, &mediaInfo{ID: id, Title: id, Duration: 120})
				if pos >= tc.start {
					want = append(want, "audio "+id)
				}
			}
			// A Telegram file_id cannot supply the bytes needed for a ZIP.
			cacheTrack(t, h.state, info.Entries[tc.start-1].ID, "Cached")
			preview := mediaPreview{IsPlaylist: true, TrackCount: tc.end, PlaylistSnapshot: youtubePlaylistSnapshot(url, info)}
			key, err := h.app.storeURL(pendingURL{URL: url, UserID: 10, ChatID: 10, Preview: preview})
			if err != nil {
				t.Fatal(err)
			}
			h.app.handleCallback(batchCallback(fmt.Sprintf("range:%d-%d:%s", tc.start, tc.end, key)))
			h.app.handleCallback(batchCallback("dl:mp3:320:" + key))
			h.deliveryPrompt(t, h.snapshot())
			checkSnapshotZIP(t, h, tc.end, want, tc.parts, func() {
				h.app.handleCallback(batchCallback("delivery:zip:mp3:320:" + key))
			})
		})
	}
}

// After preview, only individual video URLs still serve the original audio.
func checkSnapshotZIP(t *testing.T, h *batchHarness, count int, want []string, parts int, deliver func()) {
	t.Helper()
	edited, _ := fakePlaylistYTDLP(t, count)
	single, _ := fakeSearchYTDLP(t)
	dir := t.TempDir()
	listed := filepath.Join(dir, "listed")
	bin := filepath.Join(dir, "fake-yt-dlp")
	script := fmt.Sprintf(`#!/bin/sh
for last do :; done
case "$last" in
  *list=*) touch %q; exec %q "$@" ;;
  *watch\?v=*) exec %q "$@" ;;
  *) exit 2 ;;
esac
`, listed, edited, single)
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	h.app.downloader.bin = bin

	var got []string
	var documents int
	base := h.app.bot.Client.(handlerClient)
	h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if filepath.Base(r.URL.Path) == "sendDocument" {
			documents++
			file, meta, err := r.FormFile("document")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			z, err := zip.NewReader(file, meta.Size)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range z.File {
				input, err := entry.Open()
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(input)
				input.Close()
				if err != nil {
					t.Fatal(err)
				}
				if id, ok := strings.CutPrefix(string(data), "audio "); ok && !strings.Contains(entry.Name, id) {
					t.Errorf("entry %q does not match track %q", entry.Name, id)
				}
				got = append(got, string(data))
			}
		}
		base.handler.ServeHTTP(w, r)
	})}
	deliver()
	if _, err := os.Stat(listed); !os.IsNotExist(err) {
		t.Error("playlist requested again after preview")
	}
	if documents != parts || !slices.Equal(got, want) {
		t.Fatalf("got %d ZIPs with %q, want %d ZIPs with %q", documents, got, parts, want)
	}
}
