package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func reusableAlbum() pendingURL {
	const link = "https://music.youtube.com/playlist?list=PLdemo"
	info := &mediaInfo{}
	for i := range 16 {
		info.Entries = append(info.Entries, &mediaInfo{ID: fmt.Sprintf("music%06d", i), Title: fmt.Sprintf("Track %d", i), Artist: "Artist", Duration: 180})
	}
	info.Entries[13] = info.Entries[1]
	return pendingURL{URL: link, ChatID: 10, UserID: 10, Delivery: "zip", RangeStart: 2, RangeEnd: 15,
		Preview: mediaPreview{IsPlaylist: true, TrackCount: 16, PlaylistSnapshot: youtubePlaylistSnapshot(link, info)}}
}

func TestAlbumZIPCacheIdentity(t *testing.T) {
	a := newApp(t.Context(), nil, nil)
	if _, ok := a.albumKey(t.Context(), reusableAlbum(), "mp3", "best"); ok {
		t.Fatal("cache enabled by default")
	}
	a.cfg.AlbumZIPCache = true
	key, ok := a.albumKey(t.Context(), reusableAlbum(), "mp3", "best")
	if !ok {
		t.Fatal("expected eligible snapshot")
	}
	for _, tc := range []string{"artist", "order", "duration", "repeat", "range", "owner", "list", "quality", "format", "title", "group", "private", "missing", "live", "no snapshot", "host", "tracklist", "individual", "recovery", "receipt", "persisted", "batch", "short", "large"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			p := reusableAlbum()
			tracks := p.Preview.PlaylistSnapshot
			format, quality := "mp3", "best"
			allowed := true
			switch tc {
			case "artist":
				tracks[2].Artist = "Different"
			case "order":
				tracks[1], tracks[2] = tracks[2], tracks[1]
			case "duration":
				tracks[2].Seconds++
			case "repeat":
				tracks[13] = tracks[2]
			case "range":
				p.RangeStart = 1
				p.RangeEnd = 14
			case "owner":
				p.UserID, p.ChatID = 11, 11
			case "list":
				p.URL += "2"
			case "quality":
				quality = "320"
			case "format":
				format = "m4a"
			case "title":
				tracks[1].Title = "New title"
			case "group":
				p.ChatID = -10
				allowed = false
			case "private", "missing", "live":
				info := &mediaInfo{ID: tracks[1].ID, Duration: 180, IsLive: tc == "live"}
				if tc == "private" {
					info.Availability = "private"
				}
				if tc == "missing" {
					info = nil
				}
				tracks[1] = youtubePlaylistSnapshot(p.URL, &mediaInfo{Entries: []*mediaInfo{info}})[0]
				allowed = false
			case "no snapshot":
				p.Preview.PlaylistSnapshot = nil
				allowed = false
			case "host":
				p.URL = "https://notyoutube.com/playlist?list=PLdemo"
				allowed = false
			case "tracklist":
				p.Preview.Extractor = tracklistExtractor
				allowed = false
			case "individual":
				p.Delivery = "individual"
				allowed = false
			case "recovery":
				p.confirmed = map[int]bool{4: true}
				allowed = false
			case "receipt":
				ctx = context.WithValue(ctx, receiptKey{}, &deliveryReceipt{Confirmed: map[int]bool{5: true}})
				allowed = false
			case "persisted":
				data, _ := json.Marshal(p)
				p = pendingURL{}
				if err := json.Unmarshal(data, &p); err != nil {
					t.Fatal(err)
				}
				allowed = false
			case "batch":
				p.Batch = []string{p.URL}
				allowed = false
			case "short":
				p.RangeEnd = 11
				allowed = false
			case "large":
				p.Preview.PlaylistSnapshot = append(tracks, make([]playlistTrack, 60)...)
				p.Preview.TrackCount = 76
				p.RangeEnd = 75
				allowed = false
			}
			if other, ok := a.albumKey(ctx, p, format, quality); ok != allowed || other == key {
				t.Fatalf("reused=%t, eligible=%t", other == key, ok)
			}
		})
	}
}

// Flat YouTube Music listings may mark just the album as unlisted. Keep
// synthetic IDs here: no provider, account or real media is needed.
const testMusicAlbumID = "OLAK5uy_0123456789abcdefghijABCDEFGHIJxyz"

func musicAlbumListing() *mediaInfo {
	info := &mediaInfo{Type: "playlist", Extractor: "youtube:tab", ID: testMusicAlbumID, Availability: "unlisted"}
	for i := range 14 {
		info.Entries = append(info.Entries, &mediaInfo{ID: fmt.Sprintf("music%06d", i), IEKey: "Youtube", Title: "Song", Channel: "Channel", Duration: 180})
	}
	return info
}

func TestAlbumZIPMusicGuards(t *testing.T) {
	a := newApp(t.Context(), nil, nil)
	a.cfg.AlbumZIPCache = true
	for _, tc := range []string{"ordinary unlisted", "mismatched id", "malformed id", "duplicate list", "wrong extractor", "wrong type", "private", "subscriber only", "unlisted track", "private track", "live track", "unknown duration"} {
		t.Run(tc, func(t *testing.T) {
			info := musicAlbumListing()
			list := info.ID
			switch tc {
			case "ordinary unlisted":
				info.ID, list = "PLprivateLink", "PLprivateLink"
			case "mismatched id":
				list = testMusicAlbumID[:len(testMusicAlbumID)-1] + "b"
			case "malformed id":
				info.ID, list = "OLAK5uy_short", "OLAK5uy_short"
			case "duplicate list":
				list += "&list=" + info.ID
			case "wrong extractor":
				info.Extractor = "other"
			case "wrong type":
				info.Type = "multi_video"
			case "private":
				info.Availability = "private"
			case "subscriber only":
				info.Availability = "subscriber_only"
			case "unlisted track":
				info.Entries[2].Availability = "unlisted"
			case "private track":
				info.Entries[2].Availability = "private"
			case "live track":
				info.Entries[2].IsLive = true
			case "unknown duration":
				info.Entries[2].Duration = 0
			}
			u := "https://music.youtube.com/playlist?list=" + list
			p := pendingURL{URL: u, UserID: 10, ChatID: 10, Delivery: "zip", RangeStart: 1, RangeEnd: 14,
				Preview: mediaPreview{IsPlaylist: true, SourceID: info.ID, TrackCount: 14, PlaylistSnapshot: youtubePlaylistSnapshot(u, info)}}
			if _, ok := a.albumKey(t.Context(), p, "mp3", "best"); ok {
				t.Fatal("unexpected reuse of restricted or mismatched album")
			}
		})
	}
}

func TestAlbumZIPCacheDelivery(t *testing.T) {
	for _, tc := range []string{"hit", "music album", "stale", "ambiguous", "server failure", "expired", "clear", "unconfirmed upload", "partial", "oversize", "multipart", "mismatch"} {
		t.Run(tc, func(t *testing.T) {
			a, stub, calls := localZIPFixture(t)
			a.cfg.AlbumZIPCache = true
			a.cfg.MaxPlaylistTracks = maxPlaylistTracks
			a.cfg.LocalZIPCache = false // No local Bot API copy is needed.
			metrics := captureTimings(t)
			uploads, resends := 0, 0
			a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) != "sendDocument" {
					stub.ServeHTTP(w, r)
					return
				}
				if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
					uploads++
					f, _, err := r.FormFile("document")
					if err != nil {
						t.Error(err)
						return
					}
					defer f.Close()
					size, err := io.Copy(io.Discard, f)
					if err != nil {
						t.Error(err)
						return
					}
					if tc == "unconfirmed upload" {
						fmt.Fprint(w, `{"ok":true,"result":{"message_id":3}}`)
						return
					}
					if tc == "mismatch" {
						size++
					}
					fmt.Fprintf(w, `{"ok":true,"result":{"message_id":3,"document":{"file_id":"cached-%d","file_size":%d}}}`, uploads, size)
					return
				}
				resends++
				if r.FormValue("document") != fmt.Sprintf("cached-%d", uploads) || !strings.Contains(r.FormValue("caption"), "14 tracks") {
					t.Errorf("unexpected cached document %v", r.Form)
				}
				switch tc {
				case "stale":
					if resends == 1 {
						w.WriteHeader(400)
						fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: wrong file identifier"}`)
						return
					}
				case "ambiguous":
					fmt.Fprint(w, `{"ok":true,"result":{"message_id":4}}`)
					return
				case "server failure":
					w.WriteHeader(500)
					fmt.Fprint(w, `{"ok":false,"error_code":500,"description":"unconfirmed"}`)
					return
				}
				fmt.Fprint(w, `{"ok":true,"result":{"message_id":4,"document":{"file_id":"valid"}}}`)
			})}
			m := voiceMessage()
			p := reusableAlbum()
			var probe *downloader
			if tc == "music album" {
				p.URL = "https://music.youtube.com/playlist?list=" + testMusicAlbumID + "&drli=1"
				p.RangeStart, p.RangeEnd = 1, 14
				data, err := json.Marshal(musicAlbumListing())
				if err != nil {
					t.Fatal(err)
				}
				probe, _ = searchFixture(t, "cat <<'EOF'\n"+string(data)+"\nEOF\nexit 0")
			}
			choice := func(p pendingURL) {
				if probe != nil {
					preview, err := probe.preview(t.Context(), p.URL)
					if err != nil {
						t.Fatal(err)
					}
					p.Preview = preview
				}
				key, err := a.storeURL(p)
				if err != nil {
					t.Fatal(err)
				}
				a.handleDeliveryChoice(&tg.CallbackQuery{From: m.From, Message: m, Data: "delivery:zip:mp3:best:" + key})
				for len(metrics.samples) > 0 {
					a.store.recordMediaStage(t.Context(), <-metrics.samples)
				}
			}
			if tc == "partial" {
				p.Preview.PlaylistSnapshot[2].ID = ""
			}
			if tc == "multipart" {
				// Use real file sizes rather than relying on the input duration estimate.
				a.cfg.MaxFileSize = 32000
				bin := a.downloader.bin
				data, err := os.ReadFile(bin)
				if err != nil {
					t.Fatal(err)
				}
				script := strings.Replace(string(data), `printf audio > "$path"`, `head -c 4096 /dev/zero > "$path"`, 1)
				if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			choice(p)
			if tc == "multipart" {
				if uploads < 2 || len(a.albumZIPs.entries) != 0 {
					t.Fatalf("parts=%d cache=%d", uploads, len(a.albumZIPs.entries))
				}
				return
			}
			if uploads != 1 || resends != 0 {
				t.Fatalf("cold: uploads=%d resends=%d texts=%v", uploads, resends, stub.texts)
			}
			before, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "expired":
				for k, v := range a.albumZIPs.entries {
					v.expires = time.Now().Add(-time.Second)
					a.albumZIPs.set(k, v)
				}
			case "clear":
				a.handleHistoryChoice(&tg.CallbackQuery{From: m.From, Message: m, Data: "hist:clear"})
			case "oversize":
				a.cfg.MaxFileSize = 100
			}
			if tc == "oversize" {
				key, ok := a.albumKey(t.Context(), p, "mp3", "best")
				if !ok {
					t.Fatal("no key")
				}
				if handled, _ := a.tryAlbumZIP(t.Context(), key, p, "mp3", "en"); handled || resends > 0 {
					t.Fatal("sent oversized document")
				}
				return
			}
			receipt := &deliveryReceipt{Confirmed: map[int]bool{}, store: a.store}
			a.receipts.Store(int64(10), receipt)
			p.URL += "&si=different"
			choice(p)
			after, _ := os.ReadFile(calls)
			switch tc {
			case "hit", "music album":
				if uploads != 1 || resends != 1 || string(after) != string(before) || stub.fileCalls != 0 || !receipt.complete() || receipt.sent(p.RangeStart-1) || receipt.sent(p.RangeEnd+1) {
					t.Fatalf("uploads=%d replays=%d receipt=%v", uploads, resends, receipt.Confirmed)
				}
				stats, err := a.store.counters(t.Context())
				if err != nil || stats["delivered_tracks"] != 28 || stats["delivered_tracks_cached"] != 14 {
					t.Fatalf("metrics=%v err=%v", stats, err)
				}
				a.showLastPerf(m)
				last := stub.texts[len(stub.texts)-1]
				if !strings.Contains(last, "ZIP file_id delivery") || strings.Contains(last, "ZIP packaging") || strings.Contains(last, "cached-1") {
					t.Fatal(last)
				}
			case "stale":
				if resends != 1 || uploads != 2 || len(after) != 2*len(before) {
					t.Fatalf("stale: %d resends %d uploads", resends, uploads)
				}
				a.receipts.Delete(int64(10))
				choice(p)
				if resends != 2 || uploads != 2 {
					t.Fatal("did not cache replacement")
				}
			case "ambiguous", "server failure":
				if uploads != 1 || resends != 1 || len(receipt.Confirmed) != 0 || string(after) != string(before) {
					t.Fatal("unconfirmed send was retried or acknowledged")
				}
			default:
				if uploads != 2 || resends != 0 {
					t.Fatalf("unexpected reuse: %d uploads %d resends", uploads, resends)
				}
			}
		})
	}
}
