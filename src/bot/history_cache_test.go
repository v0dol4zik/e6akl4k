package main

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"musicbot/src/internal/locale"
)

func TestSingleTrackHistoryMetadata(t *testing.T) {
	const id = "abcdef12345"
	const link = "https://youtu.be/" + id
	key := sourceCacheKey("youtube", id, "mp3", "320")
	for _, tc := range []struct {
		name, title, artist string
		channel             int64
	}{
		{"cache hit", "Real title", "Real artist", 0},
		{"empty metadata", "Preview title", "Preview artist", 0},
		{"missing title", "Preview title", "Real artist", 0},
		{"missing artist", "Real title", "Preview artist", 0},
		{"cache channel", "Track " + id, "Artist", -100},
		{"fresh", "Track " + id, "Artist", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			a.cfg.CacheChatID = tc.channel
			a.cfg.YouTubeSingleExtract = true
			if err := a.setPreference(10, "mp3", "320"); err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "cache hit", "empty metadata", "missing title", "missing artist":
				preview, ok := a.directYouTubePreview(link, "mp3", "320")
				if !ok || preview.Title != "YouTube" {
					t.Fatal(preview)
				}
				entry := cachedAudio{Key: key, FileID: "file", Format: "mp3", Quality: "320"}
				if tc.name == "cache hit" {
					entry.Title, entry.Artist = tc.title, tc.artist
				} else {
					preview.Title, preview.Artist = "Preview title", "Preview artist"
					if tc.name == "missing title" {
						entry.Artist = tc.artist
					}
					if tc.name == "missing artist" {
						entry.Title = tc.title
					}
				}
				if err := h.state.putCachedAudio(t.Context(), entry); err != nil {
					t.Fatal(err)
				}
				selection, err := a.storeURL(pendingURL{URL: link, UserID: 10, ChatID: 10, Preview: preview})
				if err != nil {
					t.Fatal(err)
				}
				a.startDownload(10, 10, selection, "mp3", "320", "en", nil)
			default:
				a.handleMessage(batchMessage(link))
			}
			calls := checkDownloadOutcome(t, h, "delivered", 1)
			if tc.channel != 0 || tc.name == "fresh" {
				checkTracks(t, h.state, 1, 0)
			} else {
				checkTracks(t, h.state, 1, 1)
			}
			if tc.channel != 0 && h.count("sendAudio", calls) != 2 {
				t.Errorf("expected cache upload and delivery: %+v", calls)
			}
			items, err := h.state.recentDownloads(t.Context(), 10, 1)
			if err != nil || len(items) != 1 || items[0].CacheKey != key || items[0].Title != tc.title || items[0].Artist != tc.artist {
				t.Fatalf("history = %+v, %v; want %q by %q under %q", items, err, tc.title, tc.artist, key)
			}
		})
	}
}

func TestCacheChannelFailureHistory(t *testing.T) {
	for _, tc := range []struct {
		name, lang, key string
		failAt          int
	}{
		{"provider", "en", "cache_prepare_failed", 0},
		{"upload", "ru", "cache_prepare_failed", 1},
		{"unconfirmed send", "en", "cache_delivery_unconfirmed", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			h.app.cfg.CacheChatID = -100
			base := h.app.bot.Client.(handlerClient)
			attempts := 0
			h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) == "sendAudio" {
					attempts++
					if attempts == tc.failAt {
						_, _ = io.Copy(io.Discard, r.Body)
						fmt.Fprint(w, `{"ok":false,"error_code":500,"description":"subprocess-MARKER https://example.test/music?sig=MARKER Authorization: Bearer MARKER"}`)
						return
					}
				}
				base.handler.ServeHTTP(w, r)
			})}
			link := "https://youtu.be/11"
			if tc.failAt == 0 {
				link = "https://youtu.be/13"
			}
			selection, err := h.app.storeURL(pendingURL{URL: link, UserID: 10, ChatID: 10})
			if err != nil {
				t.Fatal(err)
			}
			receipt := &deliveryReceipt{store: h.state, Confirmed: make(map[int]bool)}
			h.app.receipts.Store(int64(10), receipt)
			h.app.startDownload(10, 10, selection, "mp3", "320", tc.lang, nil)
			if len(receipt.Confirmed) != 0 || receipt.failed {
				t.Fatalf("unexpected receipt: %+v", receipt)
			}
			calls := checkDownloadOutcome(t, h, "failed", 0)
			checkTracks(t, h.state, 0, 0)
			var reason string
			if err := h.state.db.QueryRow(`SELECT error FROM download_history`).Scan(&reason); err != nil || reason == "" || strings.Contains(reason, "MARKER") {
				t.Errorf("history error=%q err=%v", reason, err)
			}
			if tc.failAt == 2 && !strings.Contains(reason, "not confirmed") {
				t.Errorf("ambiguous outcome: %q", reason)
			}
			var last telegramCall
			for _, call := range calls {
				if strings.Contains(call.text, "MARKER") {
					t.Error("exposed diagnostic")
				}
				if call.method == "editMessageText" {
					last = call
				}
			}
			if last.form.Get("message_id") != "1" || last.text != locale.Text(tc.key, tc.lang) || strings.Contains(last.markup, "cancel_download:") || h.count("sendMessage", calls) != 1 || attempts != tc.failAt {
				t.Errorf("last edit=%+v messages=%d audio attempts=%d", last, h.count("sendMessage", calls), attempts)
			}
		})
	}
}
