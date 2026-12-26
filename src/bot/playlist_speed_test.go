package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func speedPlaylist(count int) pendingURL {
	tracks := make([]playlistTrack, count)
	for i := range tracks {
		id := fmt.Sprintf("t%010d", i+1)
		tracks[i] = playlistTrack{ID: id, Title: id, Seconds: 180}
	}
	return pendingURL{URL: "https://www.youtube.com/playlist?list=PL3", RangeStart: 1, RangeEnd: count, Preview: mediaPreview{IsPlaylist: true, TrackCount: count, PlaylistSnapshot: tracks}}
}

func speedApp(t *testing.T, bin string, width int, group func([]string)) *app {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch filepath.Base(r.URL.Path) {
		case "getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"test"}}`)
		case "sendMediaGroup":
			var media []struct{ Title string }
			if err := json.Unmarshal([]byte(r.FormValue("media")), &media); err != nil {
				t.Error(err)
			}
			var titles, messages []string
			for i, m := range media {
				titles = append(titles, m.Title)
				messages = append(messages, fmt.Sprintf(`{"message_id":%d,"audio":{"file_id":"f%d","duration":180}}`, i+1, i+1))
			}
			group(titles)
			fmt.Fprintf(w, `{"ok":true,"result":[%s]}`, strings.Join(messages, ","))
		case "sendAudio":
			group([]string{r.FormValue("title")})
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"audio":{"file_id":"f1","duration":180}}}`)
		default:
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":99}}`)
		}
	})
	bot, err := tgbotapi.NewBotAPIWithClient("token", "https://telegram.test/bot%s/%s", handlerClient{handler: handler})
	if err != nil {
		t.Fatal(err)
	}
	dl := &downloader{downloadDir: t.TempDir(), bin: bin, maxFileSize: maxFileSize, maxPlaylistTracks: 75}
	return newAppWithServices(t.Context(), bot, dl, nil, config{DownloadWorkers: 3, BatchDownloadWorkers: width, YouTubeSingleExtract: true, LookupWorkers: 2, ArchiveWorkers: 1, MaxFileSize: maxFileSize})
}

// Fixed local delays model slow tracks at the end of each original Telegram group.
// Log elapsed times for comparisons without making CI depend on machine speed.
func TestPlaylist35Timing(t *testing.T) {
	for _, width := range []int{2, 3} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			bin, _ := fixtureMediaTool(t, false, `case "$id" in *0) sleep 0.24 ;; *) sleep 0.06 ;; esac`)
			p := speedPlaylist(35)
			var start time.Time
			var first time.Duration
			var sizes []int
			var sent int
			a := speedApp(t, bin, width, func(titles []string) {
				if sent == 0 {
					first = time.Since(start)
				}
				sizes = append(sizes, len(titles))
				for _, title := range titles {
					if sent >= 35 || title != p.Preview.PlaylistSnapshot[sent].Title {
						t.Errorf("position %d: %s", sent+1, title)
					}
					sent++
				}
			})
			start = time.Now()
			report, err := a.downloadAndSendPlaylistBatches(t.Context(), 10, p, "mp3", "best", "en", nil, nil)
			t.Logf("first=%s total=%s groups=%v", first, time.Since(start), sizes)
			if !slices.Equal(sizes, []int{2, 10, 10, 10, 3}) || err != nil || report.Delivered != 35 || sent != 35 || report.Failed != 0 {
				t.Fatalf("report=%+v sent=%d err=%v", report, sent, err)
			}
			if files, err := os.ReadDir(a.downloader.downloadDir); err != nil || len(files) != 0 {
				t.Fatalf("sessions=%v err=%v", files, err)
			}
		})
	}
}

// Hold the third track open. The first pair must be delivered and track 11
// must start without waiting for track 3. Cancellation must drain every worker.
func TestPlaylistPrefetchAndCancel(t *testing.T) {
	bin, dir := blockingMediaTool(t, false)
	p := speedPlaylist(24)
	p.RangeStart = 4
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan []string, 1)
	a := speedApp(t, bin, 2, func(titles []string) { first <- titles })
	for pos := 4; pos <= 13; pos++ {
		if pos != 6 {
			releaseMarker(t, dir, p.Preview.PlaylistSnapshot[pos-1].ID)
		}
	}
	done := make(chan error, 1)
	go func() {
		report, err := a.downloadAndSendPlaylistBatches(ctx, 10, p, "mp3", "best", "en", nil, &statusReporter{ctx: ctx})
		if report.Delivered != 2 {
			err = fmt.Errorf("report=%+v: %w", report, err)
		}
		done <- err
	}()
	select {
	case titles := <-first:
		if !slices.Equal(titles, []string{"t0000000004", "t0000000005"}) {
			t.Fatalf("first=%v", titles)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked on third track")
	}
	waitMarker(t, dir, "t0000000014")
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("workers did not stop")
	}
	if active, waiting, _ := a.downloads.Snapshot(); active+waiting != 0 {
		t.Fatalf("active=%d waiting=%d", active, waiting)
	}
	if files, err := os.ReadDir(a.downloader.downloadDir); err != nil || len(files) != 0 {
		t.Fatalf("sessions=%v err=%v", files, err)
	}
}

func TestPlaylistNativeRanges(t *testing.T) {
	for _, width := range []int{1, 3} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			tool, counter := fakePlaylistYTDLP(t, 22)
			bin := filepath.Join(t.TempDir(), "probe-count")
			script := `#!/bin/sh
case " $* " in
 *" --simulate "*) echo probe >> '` + counter + `.calls' ;;
 *) echo range >> '` + counter + `.calls' ;;
esac
exec '` + tool + `' "$@"
`
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			var titles []string
			a := speedApp(t, bin, width, func(group []string) { titles = append(titles, group...) })
			p := pendingURL{URL: "https://soundcloud.com/artist/sets/local", Delivery: "individual", RangeStart: 2, RangeEnd: 22, Preview: mediaPreview{IsPlaylist: true, TrackCount: 22}}
			for run := range 2 {
				titles = nil
				report, err := a.downloadAndSendPlaylistBatches(t.Context(), 10, p, "mp3", "best", "en", nil, nil)
				if err != nil || report.Delivered != 21 || len(titles) != 21 {
					t.Fatalf("report=%+v titles=%v err=%v", report, titles, err)
				}
				for i, title := range titles {
					if title != fmt.Sprintf("Track %d", i+2) {
						t.Fatalf("index %d: %s", i, title)
					}
				}
				calls := string(mustReadFile(t, counter+".calls"))
				parts := 3
				if width > 1 {
					parts = 5
				}
				if strings.Count(calls, "probe") != run+1 || strings.Count(calls, "range") != parts*(run+1) {
					t.Fatalf("run=%d calls=%q", run, calls)
				}
			}
		})
	}
}

func TestDirectPreviewIdentity(t *testing.T) {
	for _, source := range []struct{ host, extractor string }{
		{"soundcloud.com", "Soundcloud"}, {"artist.bandcamp.com", "Bandcamp"}, {"mixcloud.com", "Mixcloud"}, {"audiomack.com", "Audiomack"}, {"www.newgrounds.com", "Newgrounds"}, {"ok.ru", "Odnoklassniki"},
	} {
		raw := "https://" + source.host + "/artist/track"
		info := &mediaInfo{ID: "abc", Extractor: source.extractor, Duration: 80}
		p := mediaPreview{URL: raw, SourceID: "abc", Extractor: source.extractor, probe: info, probedAt: time.Now(), TrackCount: 1}
		if !previewCanSkipProbe(raw, p) || previewCanSkipProbe(raw+"2", p) {
			t.Errorf("url mismatch for %s", source.host)
		}
		info.ID = "other"
		if previewCanSkipProbe(raw, p) {
			t.Errorf("wrong id accepted for %s", source.host)
		}
		info.ID = "abc"
		p.probedAt = time.Now().Add(-time.Hour)
		if previewCanSkipProbe(raw, p) {
			t.Errorf("expired metadata accepted for %s", source.host)
		}
	}
}

func TestPlaylistResumesAtUnconfirmedPositions(t *testing.T) {
	bin, dir := fixtureMediaTool(t, false, ":")
	p := speedPlaylist(14)
	p.RangeStart = 3
	receipt := &deliveryReceipt{Pending: p, Confirmed: map[int]bool{3: true, 9: true}}
	ctx := context.WithValue(t.Context(), receiptKey{}, receipt)
	var sent []string
	a := speedApp(t, bin, 3, func(group []string) { sent = append(sent, group...) })
	report, err := a.downloadAndSendPlaylistBatches(ctx, 10, p, "mp3", "best", "en", nil, nil)
	if err != nil || report.Delivered != 12 || !receipt.complete() {
		t.Fatalf("report=%+v err=%v confirmed=%v", report, err, receipt.Confirmed)
	}
	calls := string(mustReadFile(t, filepath.Join(dir, "calls.log")))
	var want []string
	for i, track := range p.Preview.PlaylistSnapshot {
		if i+1 <= 3 || i+1 == 9 {
			if strings.Contains(calls, track.ID) {
				t.Fatalf("unexpected preparation %s", track.ID)
			}
			continue
		}
		want = append(want, track.ID)
	}
	if !slices.Equal(sent, want) {
		t.Fatalf("sent=%v want=%v", sent, want)
	}
}
