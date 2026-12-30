package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
)

func TestProgressFileCanBeReopenedAndReportsBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "track.mp3")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	reporter := &statusReporter{lang: "en", updates: make(chan string, 1), lastPct: -1}
	progress := newUploadBatchProgress(context.Background(), reporter, 10)
	defer progress.cancel()
	file := progressFile{path: path, progress: progress}
	for attempt := 0; attempt < 2; attempt++ {
		name, reader, err := file.UploadData()
		if err != nil || name != "track.mp3" {
			t.Fatalf("name=%q err=%v", name, err)
		}
		data, err := io.ReadAll(reader)
		if err != nil || string(data) != "0123456789" {
			t.Fatalf("data=%q err=%v", data, err)
		}
	}
	select {
	case update := <-reporter.updates:
		// A fully read file waits for Telegram to store it.
		if !strings.Contains(update, "processing the file") || !strings.Contains(update, "10.0 B") {
			t.Fatalf("unexpected progress update: %q", update)
		}
	default:
		t.Fatal("upload progress was not reported")
	}
}

func TestProgressStopDuringEdit(t *testing.T) {
	for _, mode := range []string{"in flight", "ignores cancellation", "retry after"} {
		t.Run(mode, func(t *testing.T) {
			h := newBatchHarness(t)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				started, release := make(chan struct{}), make(chan struct{})
				attempts := 0
				h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					attempts++
					if attempts == 1 {
						close(started)
					}
					switch mode {
					case "in flight":
						<-r.Context().Done()
					case "ignores cancellation":
						<-release
					case "retry after":
						fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"busy","parameters":{"retry_after":3600}}`)
						return
					}
					fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
				})}
				msg := batchCallback("").Message
				reporter := newStatusReporter(ctx, h.app, msg, "en", "cancel")
				reporter.stage("progress")
				<-started
				synctest.Wait()
				reporter.stage("stale")
				start := time.Now()
				cancel()
				target := reporter.close()
				elapsed := time.Since(start)
				if mode == "ignores cancellation" {
					if target != nil || elapsed != cancelFeedbackTimeout {
						t.Errorf("target=%v wait=%v", target, elapsed)
					}
				} else if target != msg || elapsed != 0 {
					t.Errorf("target=%v wait=%v", target, elapsed)
				}
				close(release)
				<-reporter.done
				if attempts != 1 {
					t.Errorf("progress attempts=%d", attempts)
				}
			})
		})
	}
}

func TestTracklistRetryDuringProgressEdit(t *testing.T) {
	for _, mode := range []string{"clean", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBatchHarness(t)
				a := h.app
				a.downloads = queue.NewGate(1, 0)
				_, release, err := a.downloads.Acquire(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				const title = "clip0000001"
				lookup := holdTracklistLookup(t, a, title)
				key, err := a.storeURL(pendingURL{ChatID: -20, UserID: 10, Delivery: "individual",
					Preview: mediaPreview{IsPlaylist: true, Extractor: tracklistExtractor, TrackCount: 1, Tracks: []exportTrack{{Title: title}}}})
				if err != nil {
					t.Fatal(err)
				}
				cb := batchCallback("dl:mp3:320:" + key)
				cb.Message.Chat.ID, cb.Message.Chat.Type = -20, "supergroup"
				busy := locale.Text("queue_full", "en")
				started, unblock := make(chan struct{}), make(chan struct{})
				var retries int
				a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					method, text := filepath.Base(r.URL.Path), r.FormValue("text")
					switch {
					case text == busy:
						retries++
						want := "editMessageText"
						if mode == "timeout" {
							want = "sendMessage"
						}
						if method != want || r.FormValue("chat_id") != "-20" || !strings.Contains(r.FormValue("reply_markup"), cb.Data) {
							t.Errorf("retry via %s to %s, want %s to the original chat with keyboard", method, r.FormValue("chat_id"), want)
						}
					case method == "editMessageText" && text != locale.Text("download_starting", "en"):
						close(started)
						if mode == "timeout" {
							<-unblock
						} else {
							<-r.Context().Done()
						}
					}
					fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"chat":{"id":-20,"type":"supergroup"}}}`)
				})}
				done := make(chan struct{})
				go func() {
					defer close(done)
					a.handleDownload(cb)
				}()
				<-started
				start := time.Now()
				close(lookup)
				<-done
				close(unblock)
				synctest.Wait()
				var want time.Duration
				if mode == "timeout" {
					want = cancelFeedbackTimeout
				}
				if retries != 1 || time.Since(start) != want {
					t.Errorf("retry keyboards=%d elapsed=%v, want one after %v", retries, time.Since(start), want)
				}
			})
		})
	}
}
