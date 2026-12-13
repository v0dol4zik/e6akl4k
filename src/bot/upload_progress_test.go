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
