package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestDeliveryRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		before, partial, stream, cacheUpload bool
	}{
		{name: "before", before: true},
		{name: "confirmed"},
		{name: "shutdown during cache upload", cacheUpload: true},
		{name: "before-ack"},
		{name: "mixed", partial: true},
		{name: "stream", partial: true, stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			s := h.state
			ctx := t.Context()
			a.cfg.BatchStreamResults = tc.stream
			if err := a.setPreference(10, "mp3", "320"); err != nil {
				t.Fatal(err)
			}
			if tc.cacheUpload {
				a.cfg.CacheChatID = -100
				a.cfg.YouTubeSingleExtract = true
			} else {
				cacheTrack(t, s, "abcdef12345", "A")
			}
			u := tg.Update{UpdateID: 10, Message: batchMessage("https://youtu.be/abcdef12345")}
			if tc.partial {
				for _, id := range []string{"11", "12"} {
					if err := s.putCachedAudio(ctx, cachedAudio{Key: sourceCacheKey("youtube", id, "mp3", "320"), FileID: "cached-" + id, Title: "Track " + id, Format: "mp3", Quality: "320"}); err != nil {
						t.Fatal(err)
					}
				}
				a.handleMessage(batchMessage("https://youtu.be/11 https://youtu.be/12"))
				key := h.pendingKey(t)
				h.snapshot()
				u = tg.Update{UpdateID: 10, CallbackQuery: batchCallback("delivery:individual:mp3:320:" + key)}
			}
			if _, err := s.persistUpdate(ctx, u); err != nil {
				t.Fatal(err)
			}
			u, ok, err := s.takePersistedUpdate(ctx, false)
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			child, cancel := context.WithCancel(ctx)
			a.ctx = child
			defer cancel()
			if tc.before {
				cancel()
			} else {
				h.onSendAudio = cancel
			}
			// Successful sends delete the status rather than editing it. Even failed
			// cleanup before acknowledgement must not replay the confirmed track.
			var cleanupFailed bool
			if tc.name == "before-ack" {
				base := a.bot.Client.(handlerClient)
				a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if filepath.Base(r.URL.Path) == "deleteMessage" && r.Context().Err() == nil && child.Err() != nil {
						cleanupFailed = true
						fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"message to delete not found"}`)
						return
					}
					base.handler.ServeHTTP(w, r)
				})}
			}
			success := a.handleUpdate(u)
			h.onSendAudio = nil
			if tc.before || tc.cacheUpload {
				checkTracks(t, s, 0, 0)
			} else {
				checkTracks(t, s, 1, 1)
			}
			if success != (!tc.before && !tc.partial && !tc.cacheUpload) {
				t.Fatalf("unexpected result %t", success)
			}
			if tc.cacheUpload {
				// The cache upload must not count as a confirmed user send.
				calls := h.snapshot()
				if h.count("sendAudio", calls) != 1 {
					t.Fatalf("unexpected calls before shutdown: %+v", calls)
				}
				for _, call := range calls {
					if call.method == "sendAudio" && call.audio != "" {
						t.Fatal("sent to user before recovery")
					}
				}
			}
			if tc.name == "before-ack" {
				if !cleanupFailed {
					t.Error("expected failed status cleanup after delivery")
				}
				// Simulate process loss without running the update completion callback.
				success = false
			} else if err = s.finishUpdate(ctx, u.UpdateID, success); err != nil {
				t.Fatal(err)
			}
			if err = s.restorePersistedUpdates(ctx); err != nil {
				t.Fatal(err)
			}
			next, replay, err := s.takePersistedUpdate(ctx, false)
			if err != nil || replay == success {
				t.Fatalf("replay=%v success=%v err=%v", replay, success, err)
			}
			if replay {
				fresh := newAppWithServices(ctx, a.bot, a.downloader, s, a.cfg)
				if !fresh.handleUpdate(next) {
					t.Fatal("replay failed")
				}
				if err = s.finishUpdate(ctx, next.UpdateID, true); err != nil {
					t.Fatal(err)
				}
			}
			calls := h.snapshot()
			want := 1
			if tc.cacheUpload {
				// The cache write may have finished before shutdown. Count user sends only.
				var sends int
				for _, call := range calls {
					if call.method == "sendAudio" && call.audio == "cached-file" {
						sends++
					}
				}
				if sends != 1 {
					t.Fatalf("file_id sends after recovery=%d", sends)
				}
			} else if tc.partial {
				want = 2
			}
			if !tc.cacheUpload {
				checkTracks(t, s, want, want)
			} else if stats, err := s.stats(ctx); err != nil || stats.DeliveredTracks != 1 {
				t.Fatalf("after cache upload recovery: %+v %v", stats, err)
			}
			if tc.partial {
				var ids []string
				for _, call := range calls {
					if call.method == "sendAudio" {
						ids = append(ids, call.form.Get("audio"))
					}
				}
				if len(ids) != 2 || ids[0] != "cached-11" || ids[1] != "cached-12" {
					t.Fatalf("unexpected replay order: %v", ids)
				}
			}
			if n := h.count("sendAudio", calls); !tc.cacheUpload && n != want {
				t.Fatalf("%d sendAudio, want %d", n, want)
			}
			var n int
			if err = s.db.QueryRow(`SELECT COUNT(*) FROM delivery_receipts`).Scan(&n); err != nil || n != 0 {
				t.Fatal(n, err)
			}
		})
	}
}

func TestTracklistRetryAfterRecovery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		start, end int
		confirmed  []int
		want       []int
	}{
		{"interrupted", 1, 2, nil, []int{2}},
		{"gaps", 3, 7, []int{3, 5, 7}, []int{4, 6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			a, s, ctx := h.app, h.state, t.Context()
			a.downloader.bin, _ = fakeSearchYTDLP(t)
			tracks := make([]exportTrack, tc.end)
			for i := range tracks {
				id := fmt.Sprintf("clip%07d", i+1)
				tracks[i].Title = id
				entry := cachedAudio{Key: sourceCacheKey("youtube", id, "mp3", "320"), FileID: fmt.Sprintf("cached-%d", i+1), Title: id, Format: "mp3", Quality: "320"}
				if err := s.putCachedAudio(ctx, entry); err != nil {
					t.Fatal(err)
				}
			}
			p := pendingURL{ChatID: 10, UserID: 10, Delivery: "individual", RangeStart: tc.start, RangeEnd: tc.end,
				Preview: mediaPreview{IsPlaylist: true, Extractor: tracklistExtractor, Tracks: tracks, TrackCount: len(tracks)}}
			key, err := a.storeURL(p)
			if err != nil {
				t.Fatal(err)
			}
			u := tg.Update{UpdateID: 10, CallbackQuery: batchCallback("dl:mp3:320:" + key)}
			if _, err := s.persistUpdate(ctx, u); err != nil {
				t.Fatal(err)
			}
			if tc.confirmed == nil {
				child, cancel := context.WithCancel(ctx)
				defer cancel()
				a.ctx, h.onSendAudio = child, cancel
				if a.handleUpdate(u) {
					t.Fatal("interrupted delivery was acknowledged")
				}
				h.onSendAudio = nil
				if calls := h.snapshot(); h.count("sendAudio", calls) != 1 || !slices.ContainsFunc(calls, func(c telegramCall) bool { return c.audio == "cached-1" }) {
					t.Fatal("expected only the first cached track before shutdown")
				}
				checkTracks(t, s, 1, 1)
			} else {
				r := &deliveryReceipt{id: u.UpdateID, store: s, Pending: p, Format: "mp3", Quality: "320", Confirmed: make(map[int]bool)}
				for _, pos := range tc.confirmed {
					a.confirmMedia(r, true, true, pos)
				}
			}

			// A full lookup gate aborts preparation before the first part reaches delivery.
			h.app = newAppWithServices(ctx, a.bot, a.downloader, s, a.cfg)
			bin, queries := fakeSearchYTDLP(t)
			h.app.downloader.bin = bin
			h.app.lookups = queue.NewGate(1, 0)
			_, release, err := h.app.lookups.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !h.app.handleUpdate(u) {
				t.Fatal("recovery failed")
			}
			if err := s.finishUpdate(ctx, u.UpdateID, true); err != nil {
				t.Fatal(err)
			}
			data := "dl:mp3:320:" + h.pendingKey(t)
			if tc.confirmed != nil {
				// A second refusal must also preserve the original positions.
				h.app.handleCallback(batchCallback(data))
			}
			release()
			calls := h.snapshot()
			if len(calls) == 0 || h.count("sendAudio", calls) != 0 {
				t.Fatal("unexpected delivery during rejection")
			}
			if last := calls[len(calls)-1]; last.text != locale.Text("queue_full", "en") || !strings.Contains(last.markup, data) {
				t.Fatal("missing retry keyboard")
			}

			retry := tg.Update{UpdateID: 11, CallbackQuery: batchCallback(data)}
			if _, err := s.persistUpdate(ctx, retry); err != nil {
				t.Fatal(err)
			}
			if !h.app.handleUpdate(retry) {
				t.Fatal("retry failed")
			}
			var sent []telegramCall
			for _, call := range h.snapshot() {
				if call.method == "sendAudio" {
					sent = append(sent, call)
				}
			}
			if len(sent) != len(tc.want) {
				t.Fatalf("retried %d tracks, want positions %v", len(sent), tc.want)
			}
			var searches []string
			for i, pos := range tc.want {
				searches = append(searches, tracks[pos-1].Title)
				if sent[i].audio != fmt.Sprintf("cached-%d", pos) || !strings.Contains(sent[i].form.Get("caption"), fmt.Sprintf("[%d/%d]", pos, tc.end)) {
					t.Errorf("expected position %d, got %+v", pos, sent[i])
				}
			}
			if got := strings.Fields(string(mustReadFile(t, queries))); !slices.Equal(got, searches) {
				t.Errorf("searched %v, want %v", got, searches)
			}
			checkTracks(t, s, tc.end-tc.start+1, tc.end-tc.start+1)
		})
	}
}

func TestReceiptSelectionUsesPositions(t *testing.T) {
	r := &deliveryReceipt{Pending: pendingURL{RangeStart: 5, RangeEnd: 7, Preview: mediaPreview{IsPlaylist: true, TrackCount: 20}}, Confirmed: map[int]bool{5: true, 7: true}}
	if r.complete() || r.sent(6) {
		t.Fatal("missing track treated as delivered")
	}
	r.Confirmed[6] = true
	if !r.complete() {
		t.Fatal("range not complete")
	}
}
