package main

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestUpdateDispatcherPreservesUserOrder(t *testing.T) {
	dispatcher := newUpdateDispatcher(4)
	first := tgbotapi.Update{UpdateID: 1, Message: &tgbotapi.Message{From: &tgbotapi.User{ID: 42}}}
	second := tgbotapi.Update{UpdateID: 2, CallbackQuery: &tgbotapi.CallbackQuery{From: &tgbotapi.User{ID: 42}}}
	if !dispatcher.submit(context.Background(), first, nil) || !dispatcher.submit(context.Background(), second, nil) {
		t.Fatal("submit rejected")
	}
	key, job, ok := dispatcher.take()
	if !ok || job.update.UpdateID != 1 {
		t.Fatalf("first job=%#v ok=%v", job, ok)
	}
	ready := make(chan dispatchJob, 1)
	go func() {
		_, next, _ := dispatcher.take()
		ready <- next
	}()
	select {
	case <-ready:
		t.Fatal("second update for the same user ran concurrently")
	default:
	}
	dispatcher.done(key)
	if next := <-ready; next.update.UpdateID != 2 {
		t.Fatalf("second update=%d", next.update.UpdateID)
	}
	dispatcher.done(key)
	dispatcher.close()
}

func TestCancelUpdateCanBypassUserQueue(t *testing.T) {
	download := tgbotapi.Update{UpdateID: 10, CallbackQuery: &tgbotapi.CallbackQuery{From: &tgbotapi.User{ID: 42}, Data: "dl:mp3:320:key"}}
	cancel := tgbotapi.Update{UpdateID: 11, CallbackQuery: &tgbotapi.CallbackQuery{From: &tgbotapi.User{ID: 42}, Data: "cancel_download:key"}}
	if priorityUpdate(download) || !priorityUpdate(cancel) {
		t.Fatal("cancel callback would be blocked behind the active download")
	}
}

func TestPriorityCancelBypassesBusyWorkerAndFullQueue(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	state, err := openStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	dispatcher := newUpdateDispatcher(1)
	regular := func(id int) tgbotapi.Update {
		return tgbotapi.Update{UpdateID: id, Message: &tgbotapi.Message{From: &tgbotapi.User{ID: 42}}}
	}
	if !dispatcher.submit(ctx, regular(1), nil) {
		t.Fatal("submit active")
	}
	key, _, _ := dispatcher.take()
	defer dispatcher.done(key)
	if !dispatcher.submit(ctx, regular(2), nil) {
		t.Fatal("submit buffered")
	}
	if _, err := state.persistUpdate(ctx, regular(3)); err != nil {
		t.Fatal(err)
	}
	attempted, normalDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(normalDone)
		feedPersistedUpdates(ctx, state, false, nil, func(u tgbotapi.Update) bool { close(attempted); return dispatcher.submit(ctx, u, nil) })
	}()
	defer func() { stop(); <-normalDone }()
	select {
	case <-attempted:
	case <-time.After(time.Second):
		t.Fatal("normal feeder did not reach the full queue")
	}
	update := tgbotapi.Update{UpdateID: 4, CallbackQuery: &tgbotapi.CallbackQuery{Data: "cancel_download:key", From: &tgbotapi.User{ID: 42}}}
	if _, err := state.persistUpdate(ctx, update); err != nil {
		t.Fatal(err)
	}
	cancelled := make(chan int, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		feedPersistedUpdates(ctx, state, true, nil, func(u tgbotapi.Update) bool { cancelled <- u.UpdateID; return false })
	}()
	defer func() { stop(); <-done }()
	select {
	case id := <-cancelled:
		if id != update.UpdateID {
			t.Fatalf("priority update id=%d", id)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel blocked behind the saturated dispatcher")
	}
}

func TestPriorityCancelBoundsStalledFeedback(t *testing.T) {
	for _, stalled := range []string{"acknowledgement", "ban alert"} {
		t.Run(stalled, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBatchHarness(t)
				ctx, stop := context.WithCancel(context.Background())
				defer stop()
				h.app.ctx = ctx
				if stalled == "ban alert" {
					if _, err := h.state.banUser(ctx, 10, 99, "test ban"); err != nil {
						t.Fatal(err)
					}
				}
				feedbackStarted, release := make(chan struct{}), make(chan struct{})
				original := h.app.bot.Client.(handlerClient).handler
				h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					method := filepath.Base(r.URL.Path)
					if method != "answerCallbackQuery" {
						t.Errorf("priority callback should only acknowledge; called %s", method)
					}
					if method == "answerCallbackQuery" && r.FormValue("callback_query_id") == "first" {
						if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) != 2*time.Second {
							t.Errorf("priority feedback did not start with the two-second budget: %v", deadline)
						}
						close(feedbackStarted)
						select {
						case <-r.Context().Done():
						case <-release:
						}
					}
					original.ServeHTTP(w, r)
				})}
				first, cancelFirst := context.WithCancel(ctx)
				defer cancelFirst()
				second, cancelSecond := context.WithCancel(ctx)
				defer cancelSecond()
				h.app.active["first"] = activeDownload{cancel: cancelFirst, chatID: 10, userID: 10}
				h.app.active["second"] = activeDownload{cancel: cancelSecond, chatID: -20, userID: 20}
				secondCallback := batchCallback("cancel_download:second")
				secondCallback.ID, secondCallback.Message.MessageID = "second", 2
				secondCallback.From.ID, secondCallback.Message.Chat.ID = 21, -20
				h.app.handleUpdate(tgbotapi.Update{CallbackQuery: secondCallback}) // right chat, wrong owner
				secondCallback.From.ID, secondCallback.Message.Chat.ID = 20, -21
				h.app.handleUpdate(tgbotapi.Update{CallbackQuery: secondCallback}) // right owner, wrong chat
				if second.Err() != nil {
					t.Fatal("wrong owner or chat cancelled the second job")
				}
				secondCallback.Message.Chat.ID = -20
				firstCallback := batchCallback("cancel_download:first")
				firstCallback.ID = "first"
				for i, callback := range []*tgbotapi.CallbackQuery{firstCallback, secondCallback} {
					update := tgbotapi.Update{UpdateID: i + 1, CallbackQuery: callback}
					if inserted, err := h.state.persistUpdate(ctx, update); err != nil || !inserted {
						t.Fatalf("persist %v %v", inserted, err)
					}
					if inserted, err := h.state.persistUpdate(ctx, update); err != nil || inserted {
						t.Fatalf("duplicate persisted: %v %v", inserted, err)
					}
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					feedPersistedUpdates(ctx, h.state, true, nil, func(u tgbotapi.Update) bool { h.app.handleUpdate(u); return true })
				}()
				defer func() { stop(); close(release); <-done }()
				select {
				case <-feedbackStarted:
				case <-time.After(3 * time.Second):
					t.Fatalf("first %s did not start", stalled)
				}
				if (first.Err() == context.Canceled) != (stalled != "ban alert") {
					t.Errorf("unexpected first job state during %s: %v", stalled, first.Err())
				}
				select {
				case <-second.Done():
				case <-time.After(3 * time.Second):
					t.Fatalf("second cancellation was blocked by the first %s", stalled)
				}
			})
		})
	}
}
