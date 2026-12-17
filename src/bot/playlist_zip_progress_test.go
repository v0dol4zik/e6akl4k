package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
)

// The playlist and individual URLs serve the same IDs. Creating "pause" lets
// the test inspect Telegram edits while the fourth track is still blocked.
func newZIPReviewHarness(t *testing.T, workers int) (*batchHarness, string, string) {
	t.Helper()
	h := newBatchHarness(t)
	a := h.app
	a.cfg.DownloadWorkers, a.cfg.BatchDownloadWorkers = workers, workers
	a.downloads = queue.NewGate(workers, 0)
	const url = "https://youtube.com/playlist?list=PL3"
	info := mediaInfo{Type: "playlist", ID: "PL3", Title: "Album"}
	for pos := 1; pos <= 11; pos++ {
		id := fmt.Sprintf("original%03d", pos)
		info.Entries = append(info.Entries, &mediaInfo{ID: id, Title: id, Duration: 120, Extractor: "youtube", PlaylistIndex: pos})
	}
	data, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	single, _ := fakeSearchYTDLP(t)
	script := `#!/bin/sh
root='` + dir + `'
pause() {
  if [ -f "$root/pause" ] && [ "$1" -ge 4 ]; then
    touch "$root/blocked-$1"
    while [ ! -f "$root/release" ]; do sleep 0.01; done
  fi
}
for last do :; done
case "$last" in
  *watch\?v=original*)
    pos=${last##*original0}
    case " $* " in *" --simulate "*) ;; *) pause "${pos#0}" ;; esac
    exec "` + single + `" "$@" ;;
esac
case " $* " in
  *" --simulate "*) printf '%s' '` + string(data) + `'; exit 0 ;;
esac
while [ "$#" -gt 0 ]; do
  case "$1" in
    --paths) dir="$2"; shift 2 ;;
    --playlist-items) items="$2"; shift 2 ;;
    --print-to-file)
      case "$2" in after_move:*) manifest="$3" ;; before_dl:*) progress="$3" ;; esac
      shift 3 ;;
    *) shift ;;
  esac
done
IFS=,
for pos in $items; do
  pause "$pos"
  id=$(printf 'original%03d' "$pos")
  path="$dir/$id.mp3"
  printf '%s\n' "$pos" >> "$progress"
  printf 'audio %s' "$id" > "$path"
  printf '{"id":"%s","title":"%s","duration":120,"playlist_index":%s,"filepath":"%s","ext":"mp3","extractor":"youtube"}\n' "$id" "$id" "$pos" "$path" >> "$manifest"
done
`
	a.downloader.bin = filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(a.downloader.bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	a.handleMessage(batchMessage(url))
	key := h.pendingKey(t)
	a.handleCallback(batchCallback("dl:mp3:320:" + key))
	h.deliveryPrompt(t, h.snapshot())
	p, ok := a.getURL(key, 10, 10)
	if !ok || len(p.Preview.PlaylistSnapshot) != 11 {
		t.Fatal("missing snapshot")
	}
	for i, track := range p.Preview.PlaylistSnapshot {
		if track.ID != info.Entries[i].ID || track.Seconds != 120 {
			t.Fatalf("track %d: %+v", i, track)
		}
	}
	return h, key, dir
}

func TestPlaylistZIPProgressDuringStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		finished := make(chan int, 3)
		updates := make(chan int, 3)
		go reportPreparedTracks(ctx, finished, []int{0, 1, 2, 1}, 3, func(current, total int) {
			updates <- current
		})
		finished <- 0
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if len(updates) != 1 || <-updates != 1 {
			t.Fatal("expected progress 1/4 at the first tick")
		}
		// Finishing the repeated ID resolves two positions. The last track
		// stalls, so no further completion can trigger a missed update.
		finished <- 1
		time.Sleep(900 * time.Millisecond)
		synctest.Wait()
		if len(updates) != 0 {
			t.Fatal("updates less than a second apart")
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if len(updates) != 1 || <-updates != 3 {
			t.Error("expected progress 3/4 during stall")
		}
	})
}

func TestPlaylistZIPPreparationProgress(t *testing.T) {
	for _, lang := range []string{"en", "ru"} {
		t.Run(lang, func(t *testing.T) {
			h, key, dir := newZIPReviewHarness(t, 2)
			a := h.app
			a.setLang(10, lang)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			a.ctx = ctx
			if err := os.WriteFile(filepath.Join(dir, "pause"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { defer close(done); a.handleCallback(batchCallback("delivery:zip:mp3:320:" + key)) }()
			defer func() { cancel(); <-done }()
			waitReviewStage(t, ctx, "fourth track", func() bool {
				_, err := os.Stat(filepath.Join(dir, "blocked-4"))
				return err == nil
			})
			button := activeCancelButton(t, h)
			prefix, _, _ := strings.Cut(locale.Text("download_progress", lang, "current", "3", "total", "11", "eta", "ETA"), "ETA")
			var found bool
			deadline := time.Now().Add(2 * time.Second)
			for !found && time.Now().Before(deadline) {
				for _, call := range h.snapshot() {
					if call.method == "sendDocument" || call.text == locale.Text("zipping", lang, "count", "11") {
						t.Fatal("ZIP started before release")
					}
					if call.method != "editMessageText" {
						continue
					}
					t.Logf("before ZIP: %q, cancel=%t", call.text, strings.Contains(call.markup, button.Data))
					if strings.HasPrefix(call.text, prefix) && strings.Contains(call.markup, button.Data) {
						found = true
					}
				}
				if !found {
					time.Sleep(10 * time.Millisecond)
				}
			}
			if !found {
				t.Error("missing playlist progress with cancellation while paused")
			}
			if lang == "ru" {
				a.handleCallback(button)
			} else if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			calls := h.snapshot()
			if lang == "en" {
				if h.count("sendDocument", calls) != 1 {
					t.Fatal("missing ZIP after release")
				}
				return
			}
			terminal := false
			for _, call := range calls {
				if call.method == "sendDocument" || terminal && call.method == "editMessageText" {
					t.Errorf("late %s after cancellation: %s", call.method, call.text)
				}
				if call.text == locale.Text("download_cancelled", lang, "sent", "0") {
					terminal = true
				}
			}
			if !terminal {
				t.Error("missing cancellation feedback")
			}
		})
	}
}
