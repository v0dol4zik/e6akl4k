package main

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// Exercise the actual delivery button, not just downloadSnapshotRange: an
// entire album fitting in one ZIP used to bypass that helper altogether.
func TestAlbumZIPChoice(t *testing.T) {
	for _, scenario := range []string{"mixed", "cold", "partial", "resume", "no snapshot"} {
		t.Run(scenario, func(t *testing.T) {
			a, tg, _ := localZIPFixture(t)
			metrics := captureTimings(t)
			a.cfg.MaxPlaylistTracks = maxPlaylistTracks
			a.cfg.LocalZIPCache = scenario != "cold"
			a.cfg.BatchDownloadWorkers = 2
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			a.ctx = ctx
			const link = "https://music.youtube.com/playlist?list=PLtest"
			info := &mediaInfo{}
			for i := range 15 {
				info.Entries = append(info.Entries, &mediaInfo{ID: fmt.Sprintf("album%06d", i), Duration: 180})
			}
			info.Entries[4].ID = zipCachedID
			info.Entries[13] = info.Entries[4]
			if scenario == "partial" {
				clear(info.Entries[9:12])
			}
			p := pendingURL{URL: link, UserID: 10, ChatID: 10, RangeStart: 2, RangeEnd: 14, Preview: mediaPreview{IsPlaylist: true, TrackCount: 15, PlaylistSnapshot: youtubePlaylistSnapshot(link, info)}}
			if scenario == "resume" {
				p.confirmed = map[int]bool{4: true, 6: true, 8: true}
			}
			var dir, counter string
			if scenario == "no snapshot" {
				p.Preview.PlaylistSnapshot = nil
				a.downloader.bin, counter = fakePlaylistYTDLP(t, 15)
			} else {
				a.downloader.bin, dir = blockingMediaTool(t, false)
				for _, e := range info.Entries {
					if e != nil && e.ID != "album000001" {
						releaseMarker(t, dir, e.ID)
					}
				}
			}
			key, err := a.storeURL(p)
			if err != nil {
				t.Fatal(err)
			}
			var documents [][]byte
			a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) != "sendDocument" {
					tg.ServeHTTP(w, r)
					return
				}
				file, _, err := r.FormFile("document")
				if err != nil {
					t.Error(err)
					return
				}
				defer file.Close()
				data, err := io.ReadAll(file)
				if err != nil {
					t.Error(err)
					return
				}
				documents = append(documents, data)
				fmt.Fprint(w, `{"ok":true,"result":{"message_id":3,"document":{"file_id":"doc"}}}`)
			})}
			m := voiceMessage()
			done := make(chan struct{})
			go func() {
				defer close(done)
				a.handleDeliveryChoice(&tgbotapi.CallbackQuery{From: m.From, Message: m, Data: "delivery:zip:mp3:best:" + key})
			}()
			defer func() { cancel(); <-done }()
			if dir != "" {
				// Both positions must start while the first is still blocked.
				waitReviewStage(t, a.ctx, "two concurrent downloads", func() bool {
					select {
					case <-done:
						return true
					default:
					}
					for _, id := range []string{"album000001", "album000002"} {
						if _, err := os.Stat(filepath.Join(dir, "started-"+id)); err != nil {
							return false
						}
					}
					return true
				})
				releaseMarker(t, dir, "album000001")
			}
			<-done
			if len(documents) != 1 || tg.audioCalls != 0 {
				t.Fatalf("got %d documents, %d audio messages; status: %v", len(documents), tg.audioCalls, tg.texts)
			}
			z, err := zip.NewReader(bytes.NewReader(documents[0]), int64(len(documents[0])))
			if err != nil {
				t.Fatal(err)
			}
			if dir == "" {
				if info, err := os.Stat(counter); err != nil || info.Size() != 13 || len(z.File) != 13 {
					t.Fatalf("native fallback: %v %v, files=%d", info, err, len(z.File))
				}
				return
			}
			for len(metrics.samples) > 0 {
				a.store.recordMediaStage(t.Context(), <-metrics.samples)
			}
			a.showLastPerf(m)
			perf := tg.texts[len(tg.texts)-1]
			for _, key := range []string{"ZIP track preparation · ", "ZIP packaging · ", "telegram upload · ", fmt.Sprintf("local Telegram copies · %d", tg.fileCalls)} {
				if !strings.Contains(perf, key) || strings.Contains(perf, "source preparation · ") {
					t.Fatalf("bad ZIP timing breakdown: %s", perf)
				}
			}
			calls, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
			var n int
			unique := map[string]bool{}
			for i, e := range info.Entries[1:14] {
				if e == nil || p.confirmed[i+2] {
					continue
				}
				if n >= len(z.File) {
					t.Fatalf("only %d entries", len(z.File))
				}
				member := z.File[n]
				n++
				expected := "audio"
				if e.ID == zipCachedID && a.cfg.LocalZIPCache {
					expected = zipCachedContent
				} else {
					unique[e.ID] = true
					if !strings.Contains(member.Name, e.ID) {
						t.Fatalf("entry %d: %s want %s", n, member.Name, e.ID)
					}
				}
				f, err := member.Open()
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(f)
				f.Close()
				if err != nil || string(data) != expected {
					t.Fatalf("entry %d: %q %v", n, data, err)
				}
			}
			if n != len(z.File) || strings.Count(string(calls), "\n") != len(unique) || strings.Contains(string(calls), "probe:") || (a.cfg.LocalZIPCache && tg.fileCalls != 1) || (!a.cfg.LocalZIPCache && tg.fileCalls != 0) {
				t.Fatalf("got %d entries; getFile=%d, calls=%s", len(z.File), tg.fileCalls, calls)
			}
			if entries, err := os.ReadDir(a.downloader.downloadDir); err != nil || len(entries) != 0 {
				t.Fatalf("leaked sessions: %v %v", entries, err)
			}
		})
	}
}
