package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"musicbot/src/internal/locale"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func takeDeliveryUpdate(t *testing.T, s *store, u tg.Update) tg.Update {
	t.Helper()
	if inserted, err := s.persistUpdate(t.Context(), u); !inserted || err != nil {
		t.Fatal(inserted, err)
	}
	next, ok, err := s.takePersistedUpdate(t.Context(), priorityUpdate(u))
	if err != nil || !ok || next.UpdateID != u.UpdateID {
		t.Fatal(next.UpdateID, ok, err)
	}
	return next
}

func restartDelivery(t *testing.T, h *batchHarness) bool {
	t.Helper()
	var path string
	if err := h.state.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	if err := h.state.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.restorePersistedUpdates(t.Context()); err != nil {
		t.Fatal(err)
	}
	u, ok, err := s.takePersistedUpdate(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return false
	}
	fresh := newAppWithServices(t.Context(), h.app.bot, h.app.downloader, s, h.app.cfg)
	success := fresh.handleUpdate(u)
	if !success {
		t.Fatal("restart failed")
	}
	if err := s.finishUpdate(t.Context(), u.UpdateID, success); err != nil {
		t.Fatal(err)
	}
	return true
}

func startCachedBatch(t *testing.T, h *batchHarness) tg.Update {
	t.Helper()
	for _, id := range []string{"11", "12"} {
		if err := h.state.putCachedAudio(t.Context(), cachedAudio{Key: sourceCacheKey("youtube", id, "mp3", "320"), FileID: "cached-" + id, Title: "Track " + id, Format: "mp3", Quality: "320"}); err != nil {
			t.Fatal(err)
		}
	}
	h.app.handleMessage(batchMessage("https://youtu.be/11 https://youtu.be/12"))
	key := h.pendingKey(t)
	h.app.handleCallback(batchCallback("dl:mp3:320:" + key))
	h.deliveryPrompt(t, h.snapshot())
	return takeDeliveryUpdate(t, h.state, tg.Update{UpdateID: 10, CallbackQuery: batchCallback("delivery:individual:mp3:320:" + key)})
}

func checkDeliveryState(t *testing.T, s *store, id int, done bool) {
	t.Helper()
	var status string
	var payload, receipts int
	err := s.db.QueryRow(`SELECT status, length(payload),
		(SELECT count(*) FROM delivery_receipts WHERE update_id=u.update_id)
		FROM telegram_updates u WHERE update_id=?`, id).Scan(&status, &payload, &receipts)
	if err != nil || done && (status != "done" || payload != 0 || receipts != 0) ||
		!done && (status != "pending" || payload == 0 || receipts != 1) {
		t.Fatalf("update=%d status=%q payload=%d receipts=%d err=%v", id, status, payload, receipts, err)
	}
}

func TestDeliveryCancellationAtShutdown(t *testing.T) {
	for _, tc := range []struct {
		name                                                   string
		before, shutdownFirst, shutdownAfter, shutdownOnNotice bool
	}{
		{name: "before first send", before: true},
		{name: "late confirmation"},
		{name: "shutdown after notice", shutdownOnNotice: true},
		{name: "cancel then shutdown", shutdownAfter: true},
		{name: "shutdown then dispatched cancel", shutdownFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			u := startCachedBatch(t, h)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			a.ctx = ctx
			want := 1
			if tc.before {
				want = 0
			}
			cancel := func() {
				button := activeCancelButton(t, h)
				update := takeDeliveryUpdate(t, h.state, tg.Update{UpdateID: 11, CallbackQuery: button})
				if tc.shutdownFirst {
					stop()
				}
				if !a.handleUpdate(update) {
					t.Fatal("cancel failed")
				}
				checkDeliveryState(t, h.state, u.UpdateID, true)
				if err := h.state.finishUpdate(t.Context(), update.UpdateID, true); err != nil {
					t.Fatal(err)
				}
				if tc.shutdownAfter {
					stop()
				}
				if !tc.shutdownFirst && !tc.shutdownAfter {
					a.handleCallback(button)
				}
			}
			if !tc.before {
				// Return Telegram's positive response only after the cancel was committed.
				h.onSendAudio = cancel
			}
			base := a.bot.Client.(handlerClient)
			requests, notices := 0, 0
			a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.FormValue("text") == locale.Text("download_cancel_requested", "en") {
					checkDeliveryState(t, h.state, u.UpdateID, true)
					requests++
				}
				base.handler.ServeHTTP(w, r)
				if tc.before && strings.Contains(r.FormValue("reply_markup"), "cancel_download:") {
					cancel()
				}
				if r.FormValue("text") == locale.Text("download_cancelled", "en", "sent", fmt.Sprint(want)) {
					notices++
					if tc.shutdownOnNotice {
						stop()
					}
				}
			})}
			if !a.handleUpdate(u) {
				t.Fatal("cancelled update not terminal")
			}
			if !tc.shutdownFirst && !tc.shutdownAfter && (notices != 1 || requests != 2) {
				t.Errorf("notices=%d requests=%d", notices, requests)
			}
			checkDeliveryState(t, h.state, u.UpdateID, true)
			for _, success := range []bool{false, true, true} {
				if err := h.state.finishUpdate(t.Context(), u.UpdateID, success); err != nil {
					t.Fatal(err)
				}
			}
			checkTracks(t, h.state, want, want)
			if got := h.counter(t, "downloads_cancelled"); got != 1 {
				t.Errorf("cancellations=%d", got)
			}
			if n := h.count("sendAudio", h.snapshot()); n != want {
				t.Fatalf("before restart got %d audio", n)
			}
			if len(a.active) != 0 || len(a.activeUser) != 0 || a.receiptFor(10) != nil || diskLeaseCount(a.disk) != 0 {
				t.Fatal("download still holds resources")
			}
			if files, err := os.ReadDir(a.downloader.downloadDir); err != nil || len(files) != 0 {
				t.Fatalf("files=%v err=%v", files, err)
			}
			h.onSendAudio = nil
			if restartDelivery(t, h) || h.count("sendAudio", h.snapshot()) != 0 {
				t.Fatal("cancelled delivery resumed")
			}
		})
	}
}

func TestDeliveryCancellationWriteFailure(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			h := newBatchHarness(t)
			u := startCachedBatch(t, h)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			h.app.ctx = ctx
			base := h.app.bot.Client.(handlerClient)
			var replies []string
			h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) == "answerCallbackQuery" && r.FormValue("text") != "" {
					replies = append(replies, r.FormValue("text"))
				}
				base.handler.ServeHTTP(w, r)
			})}
			h.onSendAudio = func() {
				button := activeCancelButton(t, h)
				if _, err := h.state.db.Exec(`CREATE TEMP TRIGGER fail_cancel BEFORE UPDATE OF status ON telegram_updates
					WHEN OLD.update_id=10 BEGIN SELECT RAISE(ABORT,'write failure'); END`); err != nil {
					t.Fatal(err)
				}
				h.app.handleCallback(button)
				checkDeliveryState(t, h.state, u.UpdateID, false)
				if len(replies) != 1 || replies[0] != locale.Text("download_cancel_failed", "en") {
					t.Fatalf("failure feedback=%v", replies)
				}
				if _, err := h.state.db.Exec("DROP TRIGGER fail_cancel"); err != nil {
					t.Fatal(err)
				}
				if retry {
					h.app.handleCallback(button)
					if len(replies) != 2 || replies[1] != locale.Text("download_cancel_requested", "en") {
						t.Fatalf("retry feedback=%v", replies)
					}
				}
				stop()
			}
			if success := h.app.handleUpdate(u); success != retry {
				t.Fatalf("success=%t", success)
			}
			checkTracks(t, h.state, 1, 1)
			checkDeliveryState(t, h.state, u.UpdateID, retry)
			h.onSendAudio = nil
			h.snapshot()
			if resumed := restartDelivery(t, h); resumed == retry {
				t.Fatalf("resumed=%t", resumed)
			}
			if calls := h.snapshot(); !retry && (h.count("sendAudio", calls) != 1 || !sentSecondTrack(calls)) {
				t.Fatalf("expected only the second track: %+v", calls)
			}
		})
	}
}

func TestDeliveryCancellationWaitingForStore(t *testing.T) {
	h := newBatchHarness(t)
	u := startCachedBatch(t, h)
	a := h.app
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	a.ctx = ctx
	base := a.bot.Client
	second := make(chan struct{})
	a.bot.Client = telegramClientFunc(func(r *http.Request) (*http.Response, error) {
		if filepath.Base(r.URL.Path) == "sendAudio" && a.receiptFor(10).sent(1) {
			close(second)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return base.Do(r)
	})
	done := make(chan bool, 1)
	go func() { done <- a.handleUpdate(u) }()
	select {
	case <-second:
	case <-time.After(3 * time.Second):
		t.Fatal("second send never started")
	}
	// Hold the only connection until shutdown has interrupted the second send.
	button := activeCancelButton(t, h)
	conn, err := h.state.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waiting := h.state.db.Stats().WaitCount
	reply := make(chan string, 1)
	go func() { reply <- a.cancelActiveDownload(button) }()
	wait := func(condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for !condition() {
			if time.Now().After(deadline) {
				t.Fatal("cancellation did not advance")
			}
			time.Sleep(time.Millisecond)
		}
	}
	wait(func() bool { return h.state.db.Stats().WaitCount > waiting })
	stop()
	wait(func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.active) == 0
	})
	conn.Close()
	if <-reply != "download_cancel_requested" || !<-done {
		t.Error("cancellation not completed at shutdown")
	}
	checkTracks(t, h.state, 1, 1)
	checkDeliveryState(t, h.state, u.UpdateID, true)
	if h.counter(t, "downloads_cancelled") != 1 {
		t.Error("missing cancellation count")
	}
}

func sentSecondTrack(calls []telegramCall) bool {
	for _, c := range calls {
		if c.method == "sendAudio" && c.audio == "cached-12" {
			return true
		}
	}
	return false
}
