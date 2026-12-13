package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"musicbot/src/internal/locale"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestInlineMediaEditIsCancellable(t *testing.T) {
	for _, lateCacheHit := range []bool{false, true} {
		t.Run(fmt.Sprintf("late_cache_hit=%t", lateCacheHit), func(t *testing.T) {
			h := newInlineHarness(t)
			candidate := inlineCandidate{UserID: 10, URL: "https://youtu.be/12", CacheKey: "youtube:12:mp3:320", Title: "Second", SourceID: "12", Extractor: "youtube"}
			id, err := h.app.inline.storeCandidate(candidate)
			if err != nil {
				t.Fatal(err)
			}
			if lateCacheHit {
				cacheTrack(t, h.state, "12", "Second")
			}
			original := h.app.bot.Client.(handlerClient).handler
			var edits int
			h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) != "editMessageMedia" {
					original.ServeHTTP(w, r)
					return
				}
				edits++
				cancel := &tgbotapi.CallbackQuery{ID: "cancel", From: &tgbotapi.User{ID: 11}, InlineMessageID: "inline-message", Data: "inline_cancel:" + id}
				h.app.handleCallback(cancel)
				cancel.From.ID, cancel.InlineMessageID = 10, "wrong-message"
				h.app.handleCallback(cancel)
				if err := r.Context().Err(); err != nil {
					t.Errorf("unauthorized callback cancelled the edit: %v", err)
				}
				cancel.InlineMessageID = "inline-message"
				h.app.handleCallback(cancel)
				h.app.handleCallback(cancel)
				if err := r.Context().Err(); err != context.Canceled {
					t.Errorf("owner's callback did not cancel the media edit: %v", err)
				}
				fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"edit stopped"}`)
			})}
			h.app.handleChosenInlineResult(&tgbotapi.ChosenInlineResult{ResultID: id, From: &tgbotapi.User{ID: 10}, InlineMessageID: "inline-message"}, 1)
			checkTracks(t, h.state, 0, 0)
			var cancelledEdits int
			for _, call := range h.snapshot() {
				if call.method == "editMessageText" && strings.Contains(call.text, locale.Text("inline_cancelled", "en")) {
					cancelledEdits++
				}
			}
			stats, err := h.state.stats(context.Background())
			if edits != 1 || cancelledEdits != 1 || err != nil || stats.Cancelled != 1 || stats.DownloadsFailed != 0 {
				t.Fatalf("media edits=%d cancelled edits=%d cancelled=%d failed=%d err=%v", edits, cancelledEdits, stats.Cancelled, stats.DownloadsFailed, err)
			}
		})
	}
}

func TestCancelledPlaylistNotCountedAsFailed(t *testing.T) {
	h := newBatchHarness(t)
	h.app.downloader.bin, _ = fakePlaylistYTDLP(t, 11)
	original := h.app.bot.Client.(handlerClient).handler
	var groups, individual int
	h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "sendMediaGroup":
			groups++
			if _, err := io.CopyN(io.Discard, r.Body, 128); err != nil {
				t.Error(err)
			}
			h.app.mu.Lock()
			var key string
			for k := range h.app.active {
				key = k
			}
			h.app.mu.Unlock()
			h.app.handleCallback(batchCallback("cancel_download:" + key))
			if r.Context().Err() != context.Canceled {
				t.Error("active media group did not observe cancellation")
			}
			fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"rate limited","parameters":{"retry_after":30}}`)
			return
		case "sendAudio", "sendDocument":
			individual++
		}
		original.ServeHTTP(w, r)
	})}
	pending := pendingURL{URL: "https://www.youtube.com/playlist?list=PL3", ChatID: 10, UserID: 10, Delivery: "individual", Preview: mediaPreview{IsPlaylist: true, TrackCount: 11}}
	key, err := h.app.storeURL(pending)
	if err != nil {
		t.Fatal(err)
	}
	h.app.startDownload(10, 10, key, "mp3", "best", "en", nil)
	if groups != 1 || individual != 0 {
		t.Errorf("sent %d group(s) and %d individual file(s), want one group attempt and no fallback", groups, individual)
	}
	stats, err := h.state.stats(context.Background())
	if err != nil || stats.Cancelled != 1 || stats.DownloadsFailed != 0 || stats.DownloadsPartial != 0 {
		t.Errorf("cancelled=%d failed=%d partial=%d (err=%v), want 1/0/0", stats.Cancelled, stats.DownloadsFailed, stats.DownloadsPartial, err)
	}
	var status string
	if err := h.state.db.QueryRow(`SELECT status FROM download_history`).Scan(&status); err != nil || status != "cancelled" {
		t.Errorf("history status=%q err=%v", status, err)
	}
	if left, err := os.ReadDir(h.app.downloader.downloadDir); len(left) != 0 || err != nil {
		t.Errorf("remaining sessions=%v err=%v", left, err)
	}
	if got := diskLeaseCount(h.app.disk); got != 0 {
		t.Errorf("disk leases left: %d", got)
	}
}

func TestUploadReleasesFileOnEarlyResponse(t *testing.T) {
	const fds = "/proc/self/fd"
	if _, err := os.ReadDir(fds); err != nil {
		t.Skip(err)
	}
	h := newBatchHarness(t)
	path := filepath.Join(t.TempDir(), "track.flac")
	if err := os.WriteFile(path, make([]byte, 1<<20), 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		original := h.app.bot.Client.(handlerClient).handler
		h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if filepath.Base(r.URL.Path) != "sendDocument" {
				original.ServeHTTP(w, r)
				return
			}
			m, err := r.MultipartReader()
			if err != nil {
				t.Error(err)
				return
			}
			for {
				part, err := m.NextPart()
				if err != nil {
					t.Error(err)
					return
				}
				if part.FileName() != "" {
					if _, err := io.CopyN(io.Discard, part, 1); err != nil {
						t.Error(err)
					}
					break
				}
			}
			fmt.Fprint(w, `{"ok":false,"error_code":413,"description":"upload rejected early"}`)
		})}
		report, err := h.app.sendResultsIndividuallyWithSummary(10, []downloadResult{{FilePath: path}}, "flac", "en", false, &statusReporter{ctx: ctx})
		if err != nil {
			t.Error(err)
		}
		if report.Delivered != 0 || report.Failed != 1 || ctx.Err() != nil {
			t.Fatalf("report=%+v ctx=%v", report, ctx.Err())
		}
		synctest.Wait()
		entries, err := os.ReadDir(fds)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if target, _ := os.Readlink(filepath.Join(fds, entry.Name())); target == path {
				t.Errorf("upload kept %s open while the job was still live", path)
			}
		}
	})
}

type telegramClientFunc func(*http.Request) (*http.Response, error)

func (f telegramClientFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

// Telegram's client closes the body after decoding its reply, but before returning it to the job.
type afterResponse struct {
	io.ReadCloser
	closeHook func()
}

func (r afterResponse) Close() error {
	err := r.ReadCloser.Close()
	r.closeHook()
	return err
}

func activeCancelButton(t *testing.T, h *batchHarness) *tgbotapi.CallbackQuery {
	t.Helper()
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	for key := range h.app.active {
		return batchCallback("cancel_download:" + key)
	}
	t.Error("no active download")
	return batchCallback("cancel_download:missing")
}

func checkDownloadOutcome(t *testing.T, h *batchHarness, wantStatus string, confirmed int) []telegramCall {
	t.Helper()
	var rows int
	var status, detail string
	if err := h.state.db.QueryRow(`SELECT count(*), coalesce(min(status), ''), coalesce(min(error), '') FROM download_history`).Scan(&rows, &status, &detail); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || status != wantStatus {
		t.Errorf("history = %d rows, status %q; want one %q row", rows, status, wantStatus)
	}
	stats, err := h.state.stats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]int64{"delivered": stats.DownloadsOK, "cancelled": stats.Cancelled, "partial": stats.DownloadsPartial, "failed": stats.DownloadsFailed}
	wantCounter := wantStatus
	if wantStatus == "delivery_failed" {
		wantCounter = "failed"
	}
	if outcomes[wantCounter] != 1 || stats.DownloadsOK+stats.Cancelled+stats.DownloadsPartial+stats.DownloadsFailed != 1 {
		t.Errorf("outcome counters = %v; want only %q incremented once", outcomes, wantCounter)
	}
	calls := h.snapshot()
	var terminalCancels int
	for _, call := range calls {
		if call.method != "editMessageText" && call.method != "sendMessage" {
			continue
		}
		if call.text == "cancelled." || strings.HasPrefix(call.text, "download cancelled.") {
			terminalCancels++
			if wantStatus != "cancelled" || !strings.Contains(call.text, fmt.Sprintf("confirmed tracks: %d.", confirmed)) || !strings.Contains(call.text, "may still arrive") {
				t.Errorf("unexpected terminal cancellation via %s: %q", call.method, call.text)
			}
		}
		if wantStatus == "cancelled" && strings.HasPrefix(call.text, "done! sent:") {
			t.Errorf("cancelled job also sent a completion summary: %q", call.text)
		}
	}
	if wantStatus == "cancelled" {
		if terminalCancels != 1 || !strings.Contains(detail, fmt.Sprintf("confirmed deliveries: %d", confirmed)) {
			t.Errorf("terminal cancel notices = %d, history detail = %q; want one notice and %d confirmed deliveries", terminalCancels, detail, confirmed)
		}
	}
	return calls
}

func TestCancelRacingWithConfirmedDelivery(t *testing.T) {
	for _, source := range []string{"cached", "fresh"} {
		t.Run(source, func(t *testing.T) {
			h := newBatchHarness(t)
			if source == "cached" {
				cacheTrack(t, h.state, "12", "Second")
			}
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			h.app.ctx = ctx
			accepted, ackStarted, deleting := make(chan struct{}), make(chan struct{}), make(chan struct{})
			returnSuccess, returnAck, returnDelete := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var statusDeleted atomic.Bool
			base := h.app.bot.Client.(handlerClient)
			feedback := handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch filepath.Base(r.URL.Path) {
				case "answerCallbackQuery":
					id, text := r.FormValue("callback_query_id"), r.FormValue("text")
					want := "this download is no longer active."
					if id == "request" {
						want = "cancellation requested."
						close(ackStarted)
						select {
						case <-returnAck:
						case <-ctx.Done():
						}
					}
					if text != want {
						t.Errorf("callback %s text = %q; want %q", id, text, want)
					}
				case "deleteMessage":
					close(deleting)
					select {
					case <-returnDelete:
					case <-ctx.Done():
					}
					statusDeleted.Store(true)
				case "editMessageText":
					if statusDeleted.Load() && r.FormValue("text") == "cancelled." {
						fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"message to edit not found"}`)
						return
					}
				}
				base.handler.ServeHTTP(w, r)
			})}
			h.app.bot.Client = telegramClientFunc(func(r *http.Request) (*http.Response, error) {
				if filepath.Base(r.URL.Path) != "sendAudio" {
					return feedback.Do(r)
				}
				multipart := strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data")
				if multipart != (source == "fresh") {
					t.Errorf("unexpected upload type: %s", r.Header.Get("Content-Type"))
				}
				if multipart {
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						return nil, err
					}
				}
				resp, err := base.Do(r)
				if err == nil {
					resp.Body = afterResponse{resp.Body, func() {
						close(accepted)
						select {
						case <-returnSuccess:
							if r.Context().Err() != context.Canceled {
								t.Error("cancellation did not reach delivery")
							}
						case <-ctx.Done():
						}
					}}
				}
				return resp, err
			})
			key, err := h.app.storeURL(pendingURL{URL: "https://youtu.be/12", UserID: 10, ChatID: 10, Preview: mediaPreview{SourceID: "12", Extractor: "youtube", Title: "Second"}})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				h.app.startDownload(10, 10, key, "mp3", "320", "en", nil)
			}()
			defer func() { stop(); <-done }()
			await := func(ch <-chan struct{}, stage string) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatalf("waiting for %s: %v", stage, ctx.Err())
				}
			}
			await(accepted, "Telegram confirmation")
			button := activeCancelButton(t, h)
			button.ID = "request"
			feedbackDone := make(chan struct{})
			go func() { defer close(feedbackDone); h.app.handleCallback(button) }()
			defer func() { stop(); <-feedbackDone }()
			await(ackStarted, "cancel acknowledgement")
			close(returnSuccess)
			select {
			case <-deleting:
				late := batchCallback(button.Data)
				late.ID = "finalizing"
				h.app.handleCallback(late)
				close(returnDelete)
			case <-done:
				t.Error("confirmed delivery did not remove the download status")
			case <-ctx.Done():
				t.Fatal("job did not reach finalization")
			}
			await(done, "terminal download state")
			close(returnAck)
			await(feedbackDone, "cancel acknowledgement to finish")
			late := batchCallback(button.Data)
			late.ID = "completed"
			h.app.handleCallback(late)
			calls := checkDownloadOutcome(t, h, "delivered", 1)
			if source == "cached" {
				checkTracks(t, h.state, 1, 1)
			} else {
				checkTracks(t, h.state, 1, 0)
			}
			if h.count("sendAudio", calls) != 1 || (source == "fresh" && !h.hasText(calls, "done! sent: 1/1 tracks.")) {
				t.Errorf("confirmed delivery lost its normal success feedback: %+v", calls)
			}
		})
	}
}

func TestDownloadFailureOrCancellationHasOneOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, cancelAt, wantStatus string
		cached                     bool
	}{
		{name: "cached interrupted", cached: true, cancelAt: "upload", wantStatus: "cancelled"},
		{name: "fresh interrupted", cancelAt: "upload", wantStatus: "cancelled"},
		{name: "cached rejected", cached: true, wantStatus: "failed"},
		{name: "fresh rejected", wantStatus: "delivery_failed"},
		{name: "cancel during cached failure feedback", cached: true, cancelAt: "feedback", wantStatus: "failed"},
		{name: "cancel during fresh failure feedback", cancelAt: "feedback", wantStatus: "delivery_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			if tc.cached {
				cacheTrack(t, h.state, "12", "Second")
			}
			base := h.app.bot.Client.(handlerClient)
			requestCancel := func() {
				button := activeCancelButton(t, h)
				h.app.handleCallback(button)
				button.ID = "duplicate"
				h.app.handleCallback(button)
			}
			feedbackMethod, feedbackText := "sendMessage", "delivery rejected"
			if tc.cached {
				feedbackMethod, feedbackText = "editMessageText", locale.Text("cache_delivery_unconfirmed", "en")
			}
			var attempts, acknowledgements int
			h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch filepath.Base(r.URL.Path) {
				case "sendAudio":
					attempts++
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Error(err)
					}
					if tc.cancelAt == "upload" {
						requestCancel()
						if r.Context().Err() != context.Canceled {
							t.Error("send context still live after cancellation requests")
						}
						fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"interrupted","parameters":{"retry_after":30}}`)
					} else {
						fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"delivery rejected"}`)
					}
					return
				case feedbackMethod:
					if tc.cancelAt == "feedback" && strings.Contains(r.FormValue("text"), feedbackText) {
						requestCancel()
					}
				case "answerCallbackQuery":
					acknowledgements++
					if got := r.FormValue("text"); got != "cancellation requested." {
						t.Errorf("cancel acknowledgement = %q", got)
					}
				}
				base.handler.ServeHTTP(w, r)
			})}
			key, err := h.app.storeURL(pendingURL{URL: "https://youtu.be/12", ChatID: 10, UserID: 10, Preview: mediaPreview{SourceID: "12", Extractor: "youtube"}})
			if err != nil {
				t.Fatal(err)
			}
			h.app.startDownload(10, 10, key, "mp3", "320", "en", nil)
			calls := checkDownloadOutcome(t, h, tc.wantStatus, 0)
			var errorsShown, wantAck, wantErrors int
			for _, call := range calls {
				if call.method == feedbackMethod && strings.Contains(call.text, feedbackText) {
					errorsShown++
				}
			}
			if tc.cancelAt != "" {
				wantAck = 2
			}
			if tc.wantStatus != "cancelled" {
				wantErrors = 1
			}
			if attempts != 1 || acknowledgements != wantAck || errorsShown != wantErrors {
				t.Errorf("attempts=%d acks=%d errors=%d, want 1/%d/%d", attempts, acknowledgements, errorsShown, wantAck, wantErrors)
			}
		})
	}
}

func TestPlaylistCancelKeepsConfirmedIndividualDeliveries(t *testing.T) {
	for _, tc := range []struct {
		name, wantStatus string
		confirmed        int
	}{
		{name: "mid-batch", confirmed: 1, wantStatus: "cancelled"},
		{name: "between batches", confirmed: 10, wantStatus: "cancelled"},
		{name: "last batch complete", confirmed: 11, wantStatus: "delivered"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			h.app.downloader.bin, _ = fakePlaylistYTDLP(t, 11)
			base := h.app.bot.Client
			var individual int
			h.app.bot.Client = telegramClientFunc(func(r *http.Request) (*http.Response, error) {
				switch filepath.Base(r.URL.Path) {
				case "sendMediaGroup":
					// A definitive rejection triggers the existing individual fallback.
					return nil, &tgbotapi.Error{Code: http.StatusBadRequest, Message: "album rejected"}
				case "sendAudio":
					individual++
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						return nil, err
					}
					resp, err := base.Do(r)
					if err == nil && individual == tc.confirmed {
						resp.Body = afterResponse{resp.Body, func() {
							h.app.handleCallback(activeCancelButton(t, h))
							if r.Context().Err() != context.Canceled {
								t.Error("delivery context did not observe cancellation")
							}
						}}
					}
					return resp, err
				}
				return base.Do(r)
			})
			key, err := h.app.storeURL(pendingURL{URL: "https://www.youtube.com/playlist?list=PL3", ChatID: 10, UserID: 10, Delivery: "individual", Preview: mediaPreview{IsPlaylist: true, TrackCount: 11}})
			if err != nil {
				t.Fatal(err)
			}
			h.app.startDownload(10, 10, key, "mp3", "best", "en", nil)
			calls := checkDownloadOutcome(t, h, tc.wantStatus, tc.confirmed)
			if individual != tc.confirmed || (tc.wantStatus == "delivered" && !h.hasText(calls, "done! sent: 11/11 tracks.")) {
				t.Errorf("confirmed sends=%d (want %d), calls=%+v", individual, tc.confirmed, calls)
			}
			if left, err := os.ReadDir(h.app.downloader.downloadDir); len(left) != 0 || err != nil || diskLeaseCount(h.app.disk) != 0 {
				t.Errorf("sessions=%v leases=%d err=%v", left, diskLeaseCount(h.app.disk), err)
			}
		})
	}
}

func TestBatchCancelAtLastConfirmation(t *testing.T) {
	for _, tc := range []struct{ name, mode, method, summary string }{
		{"cached", "individual", "sendAudio", "done! sent: 2/2 tracks."},
		{"streamed", "individual", "sendAudio", "done! sent: 2/2 tracks."},
		{"archive", "zip", "sendDocument", locale.Text("zip_sent", "en")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			if tc.mode == "individual" {
				cacheTrack(t, h.state, "11", "First")
				cacheTrack(t, h.state, "12", "Second")
			}
			h.app.cfg.BatchStreamResults = tc.name == "streamed"
			base := h.app.bot.Client
			var attempts int
			h.app.bot.Client = telegramClientFunc(func(r *http.Request) (*http.Response, error) {
				if filepath.Base(r.URL.Path) != tc.method {
					return base.Do(r)
				}
				attempts++
				if tc.mode == "zip" {
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						return nil, err
					}
				}
				resp, err := base.Do(r)
				if err == nil && (tc.mode == "zip" || attempts == 2) {
					resp.Body = afterResponse{resp.Body, func() { h.app.handleCallback(activeCancelButton(t, h)) }}
				}
				return resp, err
			})
			key, err := h.app.storeURL(pendingURL{
				URL: "https://youtu.be/11", UserID: 10, ChatID: 10, Delivery: tc.mode,
				Batch:         []string{"https://youtu.be/11", "https://youtu.be/12"},
				BatchPreviews: []mediaPreview{{SourceID: "11", Extractor: "youtube"}, {SourceID: "12", Extractor: "youtube"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			h.app.startDownload(10, 10, key, "mp3", "320", "en", nil)
			calls := checkDownloadOutcome(t, h, "delivered", 2)
			if tc.mode == "zip" {
				checkTracks(t, h.state, 2, 0)
			} else {
				checkTracks(t, h.state, 2, 2)
			}
			if !h.hasText(calls, tc.summary) {
				t.Errorf("missing normal delivery summary %q", tc.summary)
			}
		})
	}
}

func TestCancellationStopsRemainingAlbumFallback(t *testing.T) {
	h := newBatchHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	original := h.app.bot.Client
	var groups, individual int
	h.app.bot.Client = telegramClientFunc(func(r *http.Request) (*http.Response, error) {
		switch filepath.Base(r.URL.Path) {
		case "sendMediaGroup":
			groups++
			// Simulate a definitive rejection, not an ambiguous transport failure.
			return nil, &tgbotapi.Error{Code: http.StatusBadRequest, Message: "album rejected"}
		case "sendAudio":
			individual++
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			// The success response may still arrive if Telegram already accepted the file.
			cancel()
		}
		return original.Do(r)
	})
	path := filepath.Join(t.TempDir(), "track.mp3")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	track := downloadResult{FilePath: path}
	report, err := h.app.sendResultsIndividually(10, []downloadResult{track, track}, "mp3", "en", &statusReporter{ctx: ctx})
	if err != nil {
		t.Fatal(err)
	}
	checkTracks(t, h.state, 1, 0)
	if groups != 1 || individual != 1 || report.Delivered != 1 {
		t.Fatalf("groups=%d individual=%d delivered=%d; want one accepted fallback and no further sends", groups, individual, report.Delivered)
	}
}

func TestMultipartAlbumDelivery(t *testing.T) {
	const rejection = `{"ok":false,"error_code":400,"description":"bad album"}`
	for _, tc := range []struct {
		name, body            string
		transportErr          error
		cancel                bool
		individual, delivered int
		unmeasured            int
	}{
		{name: "fallback", body: rejection, individual: 2, delivered: 2},
		{name: "success", body: `{"ok":true,"result":[{"message_id":1,"audio":{"file_id":"a"}},{"message_id":2,"audio":{"file_id":"a"}}]}`, delivered: 2},
		{name: "partial", body: `{"ok":true,"result":[{"message_id":1,"audio":{"file_id":"a"}}]}`, delivered: 1},
		{name: "missing audio", body: `{"ok":true,"result":[{"message_id":1},null]}`, delivered: 2, unmeasured: 2},
		{name: "duplicate and excess", body: `{"ok":true,"result":[{"message_id":1,"audio":{"file_id":"a"}},{"message_id":1,"audio":{"file_id":"a"}},{"message_id":3,"audio":{"file_id":"b"}}]}`, delivered: 2, unmeasured: 1},
		{name: "malformed", body: `{"ok":true,"result":[42]}`},
		{name: "timeout", transportErr: context.DeadlineExceeded},
		{name: "connection lost", transportErr: io.ErrUnexpectedEOF},
		{name: "incomplete", body: `{"error_code":400}`},
		{name: "cancelled", body: rejection, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBatchHarness(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			base := h.app.bot.Client
			var groups, individual int
			h.app.bot.Client = telegramClientFunc(func(r *http.Request) (*http.Response, error) {
				method := filepath.Base(r.URL.Path)
				if method != "sendMediaGroup" && method != "sendAudio" {
					return base.Do(r)
				}
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					return nil, err
				}
				if method == "sendAudio" {
					individual++
					return base.Do(r)
				}
				groups++
				if tc.cancel {
					cancel()
				}
				if tc.transportErr != nil {
					return nil, tc.transportErr
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			path := filepath.Join(t.TempDir(), "track.mp3")
			if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			track := downloadResult{FilePath: path}
			report, err := h.app.sendResultsIndividuallyWithSummary(10, []downloadResult{track, track}, "mp3", "en", false, &statusReporter{ctx: ctx})
			if err != nil {
				t.Fatal(err)
			}
			checkTracks(t, h.state, tc.delivered-tc.unmeasured, 0)
			if groups != 1 || individual != tc.individual || report.Delivered != tc.delivered || report.Failed != 2-tc.delivered || report.Interrupted != tc.cancel {
				t.Fatalf("groups=%d individual=%d report=%+v", groups, individual, report)
			}
		})
	}
}

func TestMultipartSingleTrackRejection(t *testing.T) {
	h := newBatchHarness(t)
	base := h.app.bot.Client.(handlerClient).handler
	var attempts int
	h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "sendMediaGroup":
			t.Fatal("unexpected album upload for one track")
		case "sendAudio":
			attempts++
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
				t.Fatal("expected multipart audio upload")
			}
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Fatal(err)
			}
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"bad audio"}`)
		default:
			base.ServeHTTP(w, r)
		}
	})}
	path := filepath.Join(t.TempDir(), "track.mp3")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	report, err := h.app.sendResultsIndividuallyWithSummary(10, []downloadResult{{FilePath: path}}, "mp3", "en", false)
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || report.Delivered != 0 || report.Failed != 1 || report.Interrupted {
		t.Fatalf("attempts=%d report=%+v; want one failed upload without fallback or cancellation", attempts, report)
	}
}
