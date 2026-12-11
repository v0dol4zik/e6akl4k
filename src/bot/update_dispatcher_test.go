package main

import (
	"context"
	"path/filepath"
	"testing"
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
