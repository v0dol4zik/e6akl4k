package main

import (
	"bytes"
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"musicbot/src/internal/locale"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestReportRerunDoesNotOwnConcurrentUpdate(t *testing.T) {
	for _, action := range []string{"retry", "fixok"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testReportRerun(t, action)
			})
		})
	}
}

func testReportRerun(t *testing.T, action string) {
	h := newBatchHarness(t)
	a, s := h.app, h.state
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	a.ctx = ctx
	admin := int64(10)
	if action == "fixok" {
		admin = 20
	}
	a.cfg.AdminIDs = map[int64]bool{admin: true}
	a.setLang(admin, "en")
	cacheTrack(t, s, "abcdef12345", "Retry")
	record := errorReportRecord{ID: "r1", Stage: "download", UserID: 10, ChatID: 10,
		URL: "https://youtu.be/abcdef12345", Format: "mp3 320", CreatedAt: time.Now()}
	if err := s.saveErrorReport(ctx, record); err != nil {
		t.Fatal(err)
	}
	run := func(u tg.Update) {
		t.Helper()
		if !a.handleUpdate(takeDeliveryUpdate(t, s, u)) {
			t.Fatal("update failed", u.UpdateID)
		}
		if err := s.finishUpdate(ctx, u.UpdateID, true); err != nil {
			t.Fatal(err)
		}
	}
	preview, command, download := make(chan struct{}), make(chan struct{}), make(chan struct{})
	base := a.bot.Client.(handlerClient)
	a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base.handler.ServeHTTP(w, r)
		var wait chan struct{}
		switch {
		case r.FormValue("text") == locale.Text("analyzing", "en"):
			wait = preview
		case r.FormValue("text") == locale.ChooseLanguageText:
			wait = command
		case filepath.Base(r.URL.Path) == "editMessageText" && strings.Contains(r.FormValue("reply_markup"), "cancel_download:"):
			wait = download
		}
		if wait != nil {
			select {
			case <-wait:
			case <-ctx.Done():
			}
		}
	})}
	press := tg.Update{UpdateID: 1, CallbackQuery: lastfmCallback(admin, "erp:"+action+":r1")}
	u := tg.Update{UpdateID: 2, Message: lastfmCommand(10, "/language")}
	if action == "retry" {
		// The admin's callback finishes before the next update in the same lane.
		run(press)
		synctest.Wait()
	} else {
		press.UpdateID, u.UpdateID = u.UpdateID, press.UpdateID
	}
	u = takeDeliveryUpdate(t, s, u)
	done := make(chan bool, 1)
	go func() { done <- a.handleUpdate(u) }()
	synctest.Wait()
	owner := a.receiptFor(10)
	if owner == nil || owner.id != u.UpdateID || a.activeUser[10] {
		t.Fatal("command must own a receipt but no download slot")
	}
	if action == "fixok" {
		// Another admin can act while the recipient's command is running.
		run(press)
		synctest.Wait()
	}
	var original []byte
	if err := s.db.QueryRow("SELECT payload FROM telegram_updates WHERE update_id=?", u.UpdateID).Scan(&original); err != nil || len(original) == 0 {
		t.Fatal(err)
	}
	check := func(stage string) {
		t.Helper()
		var status string
		var payload []byte
		var receipts int
		err := s.db.QueryRow(`SELECT status, payload, (SELECT count(*) FROM delivery_receipts WHERE update_id=u.update_id)
			FROM telegram_updates u WHERE update_id=?`, u.UpdateID).Scan(&status, &payload, &receipts)
		if err != nil || status != "pending" || !bytes.Equal(payload, original) || receipts != 0 || owner.Pending.URL != "" {
			t.Errorf("%s: status=%q payload=%d/%d receipts=%d borrowed=%t err=%v",
				stage, status, len(payload), len(original), receipts, owner.Pending.URL != "", err)
		}
	}
	check("before rerun")
	close(preview)
	synctest.Wait()
	button := activeCancelButton(t, h)
	check("active rerun")
	run(tg.Update{UpdateID: 3, CallbackQuery: button})
	check("after cancel")
	close(download)
	synctest.Wait()
	check("after rerun")
	if a.activeUser[10] || h.count("sendAudio", h.snapshot()) != 0 || h.counter(t, "downloads_cancelled") != 1 {
		t.Error("background download did not stop")
	}
	close(command)
	if !<-done {
		t.Fatal("command failed")
	}
	if err := s.finishUpdate(ctx, u.UpdateID, true); err != nil {
		t.Fatal(err)
	}

	// A subsequent automatic download also has no callback, but owns its update.
	if err := a.setPreference(10, "mp3", "320"); err != nil {
		t.Fatal(err)
	}
	download = make(chan struct{})
	next := takeDeliveryUpdate(t, s, tg.Update{UpdateID: 4, Message: batchMessage(record.URL)})
	go func() { done <- a.handleUpdate(next) }()
	synctest.Wait()
	current := activeCancelButton(t, h)
	run(tg.Update{UpdateID: 5, CallbackQuery: button})
	checkDeliveryState(t, s, next.UpdateID, false)
	run(tg.Update{UpdateID: 6, CallbackQuery: current})
	run(tg.Update{UpdateID: 7, CallbackQuery: current})
	checkDeliveryState(t, s, next.UpdateID, true)
	close(download)
	if !<-done || h.count("sendAudio", h.snapshot()) != 0 || h.counter(t, "downloads_cancelled") != 2 {
		t.Fatal("expected exactly one more cancellation")
	}
}
