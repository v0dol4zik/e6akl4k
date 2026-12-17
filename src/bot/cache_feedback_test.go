package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
)

func TestDelayedCacheFeedback(t *testing.T) {
	for _, tc := range []struct {
		name              string
		seconds           int
		attempts, success int
	}{
		{"short", 1, 2, 1}, {"deadline", 2, 2, 1}, {"long", 3, 2, 1},
		{"limited again", 3, 2, 0}, {"no interval", 0, 1, 0}, {"past expiry", 3600, 1, 0},
		{"at expiry", 60, 1, 0}, {"stop", 3, 1, 0}, {"cancel status", 3, 1, 0},
		{"cancel choice", 3, 1, 0}, {"consume and restore", 3, 1, 0},
		{"other user", 3, 2, 1}, {"other chat", 3, 2, 1}, {"evict", 3, 1, 0},
		{"disk full", 3, 2, 1}, {"message gone", 3, 3, 1}, {"limited fallback", 3, 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBatchHarness(t)
				a := h.app
				ctx, stop := context.WithCancel(a.ctx)
				defer stop()
				a.ctx = ctx
				a.cfg.CacheChatID = -100
				textKey, historyStatus := "queue_full", "queue_full"
				if tc.name == "disk full" {
					textKey, historyStatus = "disk_busy", "failed"
					a.disk = newDiskBudget(func() (int64, error) { return 0, nil }, 1<<30)
				} else {
					a.downloads = queue.NewGate(1, 0)
					_, release, err := a.downloads.Acquire(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
				}
				start := time.Now()
				key, err := a.storeURL(pendingURL{URL: "https://youtu.be/bbbbbbbbbbb", UserID: 10, ChatID: 10, ExpiresAt: start.Add(time.Minute)})
				if err != nil {
					t.Fatal(err)
				}
				base := a.bot.Client.(handlerClient)
				var attempts, success int
				var original string
				a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					method := filepath.Base(r.URL.Path)
					if method == "sendAudio" || method == "sendDocument" || method == "sendMediaGroup" {
						t.Errorf("feedback sent media: %s", method)
					}
					if r.FormValue("text") == locale.Text(textKey, "en") {
						attempts++
						// Check each outbound timestamp in the transport, not from the timer's caller.
						var want time.Duration
						if attempts > 1 && !(tc.name == "limited fallback" && attempts == 2) {
							want = time.Duration(tc.seconds) * time.Second
						}
						if got := time.Since(start); got != want {
							t.Errorf("attempt %d at %v, want %v", attempts, got, want)
						}
						markup := r.FormValue("reply_markup")
						if attempts == 1 {
							original = markup
						}
						if !strings.Contains(markup, `"dl:mp3:320:`+key+`"`) || markup != original || r.FormValue("chat_id") != "10" {
							t.Errorf("wrong retry choice: %v", r.Form)
						}
						fallback := tc.name == "limited fallback" && attempts > 1 || tc.name == "message gone" && attempts == 3
						if fallback && method != "sendMessage" || !fallback && (method != "editMessageText" || r.FormValue("message_id") != "1") {
							t.Errorf("wrong attempt %d: %s", attempts, method)
						}
						if tc.name == "limited fallback" && attempts == 1 || tc.name == "message gone" && attempts == 2 {
							fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"message to edit not found"}`)
							return
						}
						if attempts == 1 || tc.name == "limited again" || tc.name == "limited fallback" && attempts == 2 {
							w.WriteHeader(http.StatusTooManyRequests)
							fmt.Fprintf(w, `{"ok":false,"error_code":429,"description":"busy","parameters":{"retry_after":%d}}`, tc.seconds)
							return
						}
						success++
					}
					base.handler.ServeHTTP(w, r)
				})}
				a.startDownload(10, 10, key, "mp3", "320", "en", nil)
				synctest.Wait()
				if time.Since(start) != 0 || !a.beginUserDownload(10) {
					t.Fatal("rate limit held a user or handler slot")
				}
				a.finishUserDownload(10)
				switch tc.name {
				case "stop":
					stop()
				case "cancel status", "other user", "other chat":
					cb := activeCancelButton(t, h)
					if tc.name == "other user" {
						cb.From.ID++
					}
					if tc.name == "other chat" {
						cb.Message.Chat.ID++
					}
					want := "download_inactive"
					if tc.name == "cancel status" {
						want = "download_cancel_requested"
					}
					if got := a.cancelActiveDownload(cb); got != want {
						t.Fatalf("cancel feedback=%q, want %q", got, want)
					}
				case "cancel choice":
					a.handlePendingCancel(batchCallback("cancel:" + key))
				case "consume and restore":
					chosen, ok := a.popURL(key, 10, 10)
					if !ok {
						t.Fatal("missing selection")
					}
					a.restoreURL(key, chosen)
				case "evict":
					a.mu.Lock()
					a.removeURLLocked(key)
					a.mu.Unlock()
				}
				time.Sleep(time.Duration(tc.seconds)*time.Second + 10*time.Second)
				synctest.Wait()
				if attempts != tc.attempts || success != tc.success {
					t.Fatalf("attempts=%d successes=%d", attempts, success)
				}
				a.mu.Lock()
				active := len(a.active)
				a.mu.Unlock()
				if active != 0 {
					t.Fatal("leaked cancellation handle")
				}
				if tc.success > 0 || tc.name == "consume and restore" {
					if pending, ok := a.popURL(key, 10, 10); !ok || pending.feedback != nil {
						t.Fatal("lost or stale selection")
					}
				}
				var n int
				if err := h.state.db.QueryRow(`SELECT COUNT(*) FROM download_history WHERE status=?`, historyStatus).Scan(&n); err != nil || n != 1 {
					t.Fatalf("history rows=%d err=%v", n, err)
				}
			})
		})
	}
}
