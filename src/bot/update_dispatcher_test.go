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
	if !dispatcher.submit(context.Background(), dispatchJob{update: first}) || !dispatcher.submit(context.Background(), dispatchJob{update: second}) {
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
	if !dispatcher.submit(ctx, dispatchJob{update: regular(1)}) {
		t.Fatal("submit active")
	}
	key, _, _ := dispatcher.take()
	defer dispatcher.done(key)
	if !dispatcher.submit(ctx, dispatchJob{update: regular(2)}) {
		t.Fatal("submit buffered")
	}
	if _, err := state.persistUpdate(ctx, regular(3)); err != nil {
		t.Fatal(err)
	}
	attempted, normalDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(normalDone)
		feedPersistedUpdates(ctx, state, false, nil, func(job dispatchJob) bool { close(attempted); return dispatcher.submit(ctx, job) })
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
		feedPersistedUpdates(ctx, state, true, nil, func(job dispatchJob) bool { cancelled <- job.update.UpdateID; return false })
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
	const stalled = "acknowledgement"
	synctest.Test(t, func(t *testing.T) {
		h := newBatchHarness(t)
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		h.app.ctx = ctx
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
			feedPersistedUpdates(ctx, h.state, true, nil, func(job dispatchJob) bool { h.app.handleJob(job); return true })
		}()
		defer func() { stop(); close(release); <-done }()
		select {
		case <-feedbackStarted:
		case <-time.After(3 * time.Second):
			t.Fatalf("first %s did not start", stalled)
		}
		if first.Err() != context.Canceled {
			t.Errorf("unexpected first job state during %s: %v", stalled, first.Err())
		}
		select {
		case <-second.Done():
		case <-time.After(3 * time.Second):
			t.Fatalf("second cancellation was blocked by the first %s", stalled)
		}
	})
}

func (s *store) takePersistedUpdate(ctx context.Context, priority bool) (tgbotapi.Update, bool, error) {
	job, ok, err := s.takeDispatchJob(ctx, priority)
	return job.update, ok, err
}

func TestDownloadAllowsReadOnlyMenuInOrder(t *testing.T) {
	for _, cmd := range []string{"/help", "/settings"} {
		t.Run(cmd, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			a.setLang(10, "en")
			d := newUpdateDispatcher(5)
			d.downloading = a.isDownloading
			submit := func(id int, m *tgbotapi.Message) {
				t.Helper()
				if !d.submit(t.Context(), dispatchJob{update: tgbotapi.Update{UpdateID: id, Message: m}}) {
					t.Fatal("submit")
				}
			}
			submit(1, batchMessage("track"))
			key, _, _ := d.take()
			if !a.beginUserDownload(key) {
				t.Fatal("not admitted")
			}
			defer a.finishUserDownload(key)
			current := &deliveryReceipt{id: 1}
			a.receipts.Store(key, current)
			m := lastfmCommand(10, cmd)
			m.From.LanguageCode = "ru"
			submit(2, m)
			submit(3, batchMessage("search"))
			submit(4, lastfmCommand(10, cmd))
			if len(d.ready) != 1 {
				t.Fatal("blocked by download")
			}
			k, job, ok := d.take()
			if !ok || !job.readOnly || job.update.UpdateID != 2 || k != key || !a.handleJob(job) {
				t.Fatal("wrong job")
			}
			if got := h.snapshot(); len(got) != 1 || got[0].method != "sendMessage" || got[0].text == "" {
				t.Fatalf("menu=%v", got)
			}
			if a.receiptFor(key) != current || a.langOrDefault(key) != "en" {
				t.Fatal("replaced active receipt or language")
			}
			d.done(k)
			if len(d.ready) != 0 {
				t.Fatal("search or later menu overtook owner")
			}
			a.finishUserDownload(key)
			d.done(key)
			for _, id := range []int{3, 4} {
				if len(d.ready) != 1 {
					t.Fatal("missing update")
				}
				k, j, _ := d.take()
				if j.readOnly || j.update.UpdateID != id {
					t.Fatal("lost order")
				}
				d.done(k)
			}
			d.close()
			if _, _, ok := d.take(); ok {
				t.Fatal("duplicate dispatch")
			}
		})
	}
}

func TestPrivateMenuRequiresBarePrivateCommand(t *testing.T) {
	group := lastfmCommand(10, "/help")
	group.Chat.Type = "group"
	for _, m := range []*tgbotapi.Message{group, batchMessage("/help"), lastfmCommand(10, "/settings@other"), lastfmCommand(10, "/settings extra"), lastfmCommand(10, "/edit"), lastfmCommand(10, "/language")} {
		if privateMenu(tgbotapi.Update{Message: m}) {
			t.Errorf("unexpected concurrent command %q", m.Text)
		}
	}
	d := newUpdateDispatcher(4)
	d.downloading = func(int64) bool { return true }
	for i, m := range []*tgbotapi.Message{batchMessage("download"), lastfmCommand(10, "/help")} {
		d.submit(t.Context(), dispatchJob{update: tgbotapi.Update{UpdateID: i + 1, Message: m}})
		if i == 0 {
			d.take()
		}
	}
	// Finishing the download while the menu waits for a worker must not enqueue it twice.
	d.done(10)
	if len(d.ready) != 1 {
		t.Fatalf("ready=%v", d.ready)
	}
	key, job, _ := d.take()
	d.done(key)
	if !job.readOnly || len(d.ready) != 0 || len(d.busy) != 0 {
		t.Fatal("duplicate or leaked work")
	}
}
