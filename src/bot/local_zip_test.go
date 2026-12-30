package main

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"musicbot/src/internal/queue"
)

const zipCachedID = "abcdefghijk"
const zipCachedContent = "cached mp3 bytes"

func localZIPFixture(t *testing.T) (*app, *voiceTestTelegram, string) {
	t.Helper()
	a, tg := newVoiceTestApp(t, fullSongLookup)
	a.cfg.LocalZIPCache = true
	a.cfg.YouTubeSingleExtract = true
	a.cfg.TelegramAPIURL = "http://telegram-bot-api:8081"
	a.cfg.TelegramFileDir = t.TempDir()
	tg.filePath = filepath.Join(a.cfg.TelegramFileDir, a.bot.Token, "music", "file.mp3")
	tg.fileSize = len(zipCachedContent)
	if err := os.MkdirAll(filepath.Dir(tg.filePath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tg.filePath, []byte(zipCachedContent), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.store.putCachedAudio(t.Context(), cachedAudio{Key: sourceCacheKey("youtube", zipCachedID, "mp3", "best"), FileID: "voice", Title: "Title", Artist: "Artist", Format: "mp3", Quality: "best", Size: int64(tg.fileSize)}); err != nil {
		t.Fatal(err)
	}
	bin, logDir := fixtureMediaTool(t, false, ":")
	a.downloader.bin = bin
	a.voiceFiles = nil
	return a, tg, filepath.Join(logDir, "calls.log")
}

func TestLocalZIPMixedAndRepeated(t *testing.T) {
	a, tg, log := localZIPFixture(t)
	// One free worker and no queue for new jobs. Both positions must use the
	// same collection admission, even if getFile starts first.
	a.downloads = queue.NewGate(2, 0)
	_, release, err := a.downloads.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	const miss = "abcdefghijZ"
	pending := pendingURL{Delivery: "zip", Preview: mediaPreview{IsPlaylist: true, TrackCount: 3, PlaylistSnapshot: []playlistTrack{{ID: zipCachedID}, {ID: miss}, {ID: zipCachedID}}}}
	results, err := a.downloadSnapshotRange(t.Context(), pending, "mp3", "best", "en", 1, 3, nil)
	if err != nil || len(results) != 3 {
		t.Fatal(results, err)
	}
	defer a.downloader.clearSessions(results)
	calls, err := os.ReadFile(log)
	if err != nil || string(calls) != "download:"+miss+"\n" || tg.fileCalls != 1 {
		t.Fatalf("calls %s getFile=%d err=%v", calls, tg.fileCalls, err)
	}
	path := filepath.Join(t.TempDir(), "tracks.zip")
	if err := createZIP(path, results, true); err != nil {
		t.Fatal(err)
	}
	z, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	if len(z.File) != 3 {
		t.Fatalf("entries=%d", len(z.File))
	}
	for i, want := range []string{zipCachedContent, "audio", zipCachedContent} {
		f, err := z.File[i].Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(f)
		f.Close()
		if err != nil || string(data) != want || strings.Contains(z.File[i].Name, a.bot.Token) {
			t.Fatalf("entry %d %q: %v", i, data, err)
		}
	}
	data, err := os.ReadFile(tg.filePath)
	if err != nil || string(data) != zipCachedContent {
		t.Fatal("original file consumed", err)
	}
}

func TestLocalZIPGuardsAndFallback(t *testing.T) {
	for _, scenario := range []string{"disabled", "cloud", "ordinary", "relative", "escape", "size", "short", "wrong id", "wrong quality", "expired", "full", "no space", "cancelled", "tracklist"} {
		t.Run(scenario, func(t *testing.T) {
			a, tg, log := localZIPFixture(t)
			ctx := t.Context()
			quality := "best"
			var wantErr error
			item := (playlistTrack{ID: zipCachedID}).item(true)
			item.Delivery = "zip"
			getFiles := 0
			switch scenario {
			case "disabled":
				a.cfg.LocalZIPCache = false
			case "cloud":
				a.cfg.TelegramAPIURL = ""
			case "ordinary":
				item.Delivery = "individual"
			case "relative":
				tg.filePath = "music/file.mp3"
				getFiles = 1
			case "escape":
				outside := filepath.Join(t.TempDir(), "elsewhere")
				if err := os.Rename(tg.filePath, outside); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, tg.filePath); err != nil {
					t.Fatal(err)
				}
				getFiles = 1
			case "size":
				tg.fileSize++
				getFiles = 1
			case "short":
				if err := os.Truncate(tg.filePath, 2); err != nil {
					t.Fatal(err)
				}
				getFiles = 1
			case "wrong id":
				item.Preview.SourceID = "12345678901"
			case "wrong quality":
				quality = "320"
			case "expired":
				if _, err := a.store.db.Exec(`UPDATE audio_cache SET updated_at=1`); err != nil {
					t.Fatal(err)
				}
			case "full":
				a.downloads = queue.NewGate(1, 0)
				_, release, err := a.downloads.Acquire(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				wantErr = queue.ErrFull
			case "no space":
				a.disk = newDiskBudget(func() (int64, error) { return 1, nil }, 1)
				wantErr = errDiskFull
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				wantErr = context.Canceled
			case "tracklist":
				a.searches.put(searchKey("Artist Title"), searchPage{videos: []searchVideo{{id: zipCachedID, title: "Title", artist: "Artist"}}})
				getFiles = 1
			}
			var results []downloadResult
			var err error
			if scenario == "tracklist" {
				results, err = a.downloadTracklistRange(ctx, []exportTrack{{Title: "Title", Artist: "Artist"}}, "mp3", quality, "en", 1, 1, 1, nil)
			} else {
				results, err = a.downloadConcurrent(ctx, []pendingURL{item}, "mp3", quality, nil)
			}
			a.downloader.clearSessions(results)
			if !errors.Is(err, wantErr) || tg.fileCalls != getFiles {
				t.Fatalf("got %v want %v; getFile=%d want %d", err, wantErr, tg.fileCalls, getFiles)
			}
			calls, _ := os.ReadFile(log)
			if wantErr == nil && scenario != "tracklist" {
				if !strings.Contains(string(calls), "download:"+zipCachedID) {
					t.Fatalf("no fallback %q", calls)
				}
			} else if len(calls) != 0 {
				t.Fatalf("unexpected source call %q", calls)
			}
			if entries, err := os.ReadDir(a.downloader.downloadDir); err != nil || len(entries) != 0 {
				t.Fatal("session leak", err, entries)
			}
		})
	}
}
