package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func rangeMarkup(t *testing.T, tg *batchHarness, method string) []tgbotapi.InlineKeyboardButton {
	t.Helper()
	calls := tg.snapshot()
	if len(calls) != 1 || calls[0].method != method || calls[0].form.Get("chat_id") != "10" {
		t.Fatalf("want %s, got %+v", method, calls)
	}
	if method == "editMessageReplyMarkup" && calls[0].form.Get("message_id") != "1" {
		t.Fatal("navigation edited a different message")
	}
	var markup tgbotapi.InlineKeyboardMarkup
	if err := json.Unmarshal([]byte(calls[0].markup), &markup); err != nil {
		t.Fatal(err)
	}
	var buttons []tgbotapi.InlineKeyboardButton
	for _, row := range markup.InlineKeyboard {
		buttons = append(buttons, row...)
	}
	if len(buttons) > 17 {
		t.Fatalf("%d buttons", len(buttons))
	}
	for _, b := range buttons {
		if b.CallbackData == nil || len(*b.CallbackData) == 0 || len(*b.CallbackData) > 64 {
			t.Fatalf("invalid callback: %+v", b)
		}
	}
	return buttons
}

func TestPlaylistPaginationReachability(t *testing.T) {
	for _, tc := range []struct{ count, limit int }{{500, 5}, {1000, 25}, {503, 5}, {13, 1}, {1, 5}, {5, 5}, {4, 5}} {
		t.Run(fmt.Sprintf("%d_by_%d", tc.count, tc.limit), func(t *testing.T) {
			tg := newBatchHarness(t)
			a := tg.app
			a.cfg.MaxPlaylistTracks = tc.limit
			a.presentPastedTracklist(musicLinkMessage(""), make([]exportTrack, tc.count), "en")
			buttons := rangeMarkup(t, tg, "sendMessage")
			key := strings.Split(*buttons[0].CallbackData, ":")[2]
			if err := a.setPreference(10, "mp3", "320"); err != nil {
				t.Fatal(err)
			}
			original, _ := a.getURL(key, 10, 10)
			nextPosition := 1
			for page := 1; ; page++ {
				var next, prev string
				if len(buttons) > 15 {
					t.Fatalf("%d buttons", len(buttons))
				}
				for _, b := range buttons {
					data := *b.CallbackData
					if data == "cancel:"+key {
						continue
					}
					parts := strings.Split(data, ":")
					if len(parts) != 3 || parts[0] != "range" || parts[2] != key {
						t.Fatalf("unexpected %q", data)
					}
					switch parts[1] {
					case fmt.Sprintf("page%d", page+1):
						next = data
						continue
					case fmt.Sprintf("page%d", page-1):
						prev = data
						continue
					}
					start, end, ok := playlistRange(parts[1], tc.count, tc.limit)
					if !ok || end-start+1 > tc.limit {
						t.Fatalf("invalid range %s", data)
					}
					if tc.count > tc.limit && b.Text != fmt.Sprintf("%d–%d", start, end) {
						t.Fatalf("label %q for %s", b.Text, data)
					}
					if start != nextPosition {
						t.Fatalf("got %s at %d", data, nextPosition)
					}
					nextPosition = end + 1
				}
				if (prev != "") != (page > 1) {
					t.Fatalf("page %d previous=%q", page, prev)
				}
				if page > 1 {
					a.handleCallback(batchCallback(prev))
					previous := rangeMarkup(t, tg, "editMessageReplyMarkup")
					forward := fmt.Sprintf("range:page%d:%s", page, key)
					requireButton(t, previous, forward)
					a.handleCallback(batchCallback(forward))
					rangeMarkup(t, tg, "editMessageReplyMarkup")
				}
				if next == "" {
					break
				}
				a.handleCallback(batchCallback(next))
				buttons = rangeMarkup(t, tg, "editMessageReplyMarkup")
			}
			pending, ok := a.getURL(key, 10, 10)
			if !ok || pending.RangeStart != 0 || pending.RangeEnd != 0 || pending.ExpiresAt != original.ExpiresAt {
				t.Fatal("navigation changed pending request")
			}
			if nextPosition != tc.count+1 {
				t.Fatalf("only positions 1–%d of %d reachable", nextPosition-1, tc.count)
			}
		})
	}
}

func requireButton(t *testing.T, buttons []tgbotapi.InlineKeyboardButton, data string) {
	t.Helper()
	for _, b := range buttons {
		if *b.CallbackData == data {
			return
		}
	}
	t.Fatalf("missing %q", data)
}

func TestPlaylistPaginationSelection(t *testing.T) {
	for _, tc := range []struct{ count, limit, start, end int }{
		{500, 5, 1, 5}, {500, 5, 251, 255}, {500, 5, 496, 500}, {503, 5, 501, 503},
		{1000, 25, 1, 25}, {1000, 25, 501, 525}, {1000, 25, 976, 1000},
	} {
		t.Run(fmt.Sprintf("%d_%d-%d", tc.count, tc.start, tc.end), func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			a.cfg.MaxPlaylistTracks = tc.limit
			entries := make([]*mediaInfo, tc.count)
			var want []string
			for pos := tc.start; pos <= tc.end; pos++ {
				id := fmt.Sprintf("%011d", pos)
				if pos == tc.end {
					id = entries[tc.start-1].ID
				}
				entries[pos-1] = &mediaInfo{ID: id, Title: id}
				if err := h.state.putCachedAudio(t.Context(), cachedAudio{Key: sourceCacheKey("youtube", id, "mp3", "320"), FileID: id, Title: id, Format: "mp3", Quality: "320"}); err != nil {
					t.Fatal(err)
				}
				want = append(want, id)
			}
			url := "https://youtube.com/playlist?list=PLx"
			snapshot := youtubePlaylistSnapshot(url, &mediaInfo{Entries: entries})
			if len(snapshot) != min(tc.count, maxExportTracks) {
				t.Fatal("unexpected snapshot length")
			}
			key, err := a.storeURL(pendingURL{ChatID: 10, UserID: 10, URL: url, Preview: mediaPreview{IsPlaylist: true, TrackCount: tc.count, PlaylistSnapshot: snapshot}})
			if err != nil {
				t.Fatal(err)
			}
			a.sendText(10, "preview", "", rangeKeyboard(key, tc.count, tc.limit, "en"))
			buttons := rangeMarkup(t, h, "sendMessage")
			for page := 2; page <= 1+(tc.start-1)/(12*tc.limit); page++ {
				data := fmt.Sprintf("range:page%d:%s", page, key)
				requireButton(t, buttons, data)
				a.handleCallback(batchCallback(data))
				buttons = rangeMarkup(t, h, "editMessageReplyMarkup")
			}
			requireButton(t, buttons, "export:"+key)
			requireButton(t, buttons, "cover:"+key)
			choice := fmt.Sprintf("range:%d-%d:%s", tc.start, tc.end, key)
			requireButton(t, buttons, choice)
			a.handleCallback(batchCallback(choice))
			format := "dl:mp3:320:" + key
			requireButton(t, rangeMarkup(t, h, "editMessageText"), format)
			a.handleCallback(batchCallback(choice))
			a.handleCallback(batchCallback("range:page1:" + key))
			a.handleCallback(batchCallback("range:2-3:" + key))
			if len(h.snapshot()) != 0 {
				t.Fatal("stale callback changed selection UI")
			}
			p, ok := a.getURL(key, 10, 10)
			if !ok || p.RangeStart != tc.start || p.RangeEnd != tc.end || selectedTrackCount(p) > tc.limit {
				t.Fatal("incorrect selection")
			}
			a.handleCallback(batchCallback(format))
			if len(want) > playlistZIPThreshold {
				delivery := "delivery:individual:mp3:320:" + key
				requireButton(t, rangeMarkup(t, h, "editMessageText"), delivery)
				a.handleCallback(batchCallback(delivery))
			}
			a.handleCallback(batchCallback(format))
			var got []string
			for _, call := range h.snapshot() {
				if call.method == "sendAudio" {
					got = append(got, call.audio)
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("delivered %v, want %v", got, want)
			}
		})
	}
}

func TestPlaylistPaginationRejectsInvalidCallbacks(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	a.cfg.MaxPlaylistTracks = 5
	p := pendingURL{ChatID: 10, UserID: 10, Preview: mediaPreview{IsPlaylist: true, TrackCount: 500}}
	key, err := a.storeURL(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, choice := range []string{"page2", "61-65"} {
		cb := batchCallback("range:" + choice + ":" + key)
		cb.From.ID = 11
		a.handleCallback(cb)
		cb.From.ID = 10
		cb.Message.Chat.ID = 11
		a.handleCallback(cb)
		cb.Message = nil
		a.handleCallback(cb)
	}
	for _, choice := range []string{"page", "page-1", "page0", "page10", "page+2", "page02", "page99999999999999999999", "abc", "+1-3", "1-6", "500-501", "3-1", "0-1"} {
		a.handleCallback(batchCallback("range:" + choice + ":" + key))
	}
	a.handleCallback(batchCallback("dl:mp3:320:" + key))
	a.handleCallback(batchCallback("delivery:individual:mp3:320:" + key))
	if pending, ok := a.getURL(key, 10, 10); !ok || pending.RangeStart != 0 || pending.Delivery != "" {
		t.Fatal("invalid callback modified request")
	}
	p.ExpiresAt = time.Now().Add(-time.Hour)
	for _, choice := range []string{"page2", "61-65"} {
		expired, err := a.storeURL(p)
		if err != nil {
			t.Fatal(err)
		}
		a.handleCallback(batchCallback("range:" + choice + ":" + expired))
	}
	for _, call := range h.snapshot() {
		if call.method != "sendMessage" || call.markup != "" {
			t.Fatalf("unexpected %s", call.method)
		}
	}
}

func TestPlaylistPaginationSearchedTracks(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	a.setLang(10, "ru")
	a.cfg.MaxPlaylistTracks = 5
	a.downloader.bin, _ = fakeSearchYTDLP(t)
	if err := a.setPreference(10, "mp3", "320"); err != nil {
		t.Fatal(err)
	}
	tracks := make([]exportTrack, 63)
	want := []string{"aaaaaaaaaaa", "bbbbbbbbbbb", "aaaaaaaaaaa"}
	for i, id := range want {
		tracks[60+i] = exportTrack{Title: id}
		cacheTrack(t, h.state, id, id)
	}
	a.presentPastedTracklist(musicLinkMessage(""), tracks, "ru")
	buttons := rangeMarkup(t, h, "sendMessage")
	key := strings.Split(*buttons[0].CallbackData, ":")[2]
	next := "range:page2:" + key
	requireButton(t, buttons, next)
	if buttons[len(buttons)-2].Text != "далее 2/2 →" {
		t.Fatal("missing localized next button")
	}
	a.handleCallback(batchCallback(next))
	buttons = rangeMarkup(t, h, "editMessageReplyMarkup")
	if buttons[len(buttons)-2].Text != "← назад 1/2" {
		t.Fatal("missing localized previous button")
	}
	choice := "range:61-63:" + key
	requireButton(t, buttons, choice)
	a.handleCallback(batchCallback(choice))
	var got []string
	for _, call := range h.snapshot() {
		if call.method == "sendAudio" {
			got = append(got, call.form.Get("title"))
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("delivered %v, want %v", got, want)
	}
}

func TestPlaylistPaginationOriginalButtonAfterNavigation(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejectEdit=%t", reject), func(t *testing.T) {
			h := newBatchHarness(t)
			h.rejectMarkupEdit = reject
			a := h.app
			a.cfg.MaxPlaylistTracks = 5
			a.presentPastedTracklist(musicLinkMessage(""), make([]exportTrack, 65), "en")
			key := h.pendingKey(t)
			buttons := rangeMarkup(t, h, "sendMessage")
			first, next := "range:1-5:"+key, "range:page2:"+key
			requireButton(t, buttons, first)
			requireButton(t, buttons, next)
			before, _ := a.getURL(key, 10, 10)
			// Navigation must never enter the download queue or invoke the downloader.
			a.downloads, a.downloader = nil, nil
			a.handleCallback(batchCallback(next))
			attempt := rangeMarkup(t, h, "editMessageReplyMarkup")
			requireButton(t, attempt, "range:61-65:"+key)
			if p, ok := a.getURL(key, 10, 10); !ok || p.RangeStart != 0 || p.RangeEnd != 0 || p.ExpiresAt != before.ExpiresAt {
				t.Fatal("navigation consumed or changed the pending selection")
			}
			// A delayed callback from the previous page, or the retained keyboard.
			a.handleCallback(batchCallback(first))
			requireButton(t, rangeMarkup(t, h, "editMessageText"), "dl:mp3:320:"+key)
			if p, ok := a.getURL(key, 10, 10); !ok || p.RangeStart != 1 || p.RangeEnd != 5 {
				t.Fatal("original range was not selected")
			}
		})
	}
}
