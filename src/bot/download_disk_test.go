package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const reviewDiskFloor = 512 << 20
const reviewPlaylistURL = "https://www.youtube.com/playlist?list=PL3"

// The available-space function is synthetic. The child writes only these small,
// real files under t.TempDir: an oversized write shows a real side effect, not a
// mock reporting ENOSPC for the bot.
func diskReviewYTDLP(t *testing.T, ext, write string) (bin, started string) {
	t.Helper()
	dir := t.TempDir()
	bin, started = filepath.Join(dir, "yt-dlp"), filepath.Join(dir, "started")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
out=''; manifest=''; items=''; last=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --paths) out="$2"; shift 2 ;;
    --playlist-items) items="$2"; shift 2 ;;
    --print-to-file)
      case "$2" in after_move:*) manifest="$3";; esac
      shift 3 ;;
    *) last="$1"; shift ;;
  esac
done
id="${last##*/}"
if [ -z "$out" ]; then
  printf '%%s' '{"_type":"playlist","entries":[{"id":"p1","title":"Track 1","duration":1},{"id":"p2","title":"Track 2","duration":1}]}'
  exit 0
fi
if [ "$id" = probe-info.json ]; then id=1_2; fi
printf 'transfer\n' >> %q
IFS=,
for item in ${items:-1}; do
  if [ -n "$items" ]; then id="p$item"; fi
  path="$out/$id.%s"
  %s
  printf '{"id":"%%s","title":"Track","playlist_index":%%s,"filepath":"%%s"}\n' "$id" "$item" "$path" >> "$manifest"
done
`, started, ext, write)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, started
}

const reviewTrackBytes = `dd if=/dev/zero of="$path" bs=1024 count=96 status=none`

func diskReviewApp(t *testing.T, bin string, headroom int64) *app {
	t.Helper()
	dl := &downloader{downloadDir: t.TempDir(), bin: bin, maxFileSize: maxFileSize}
	a := newAppWithServices(t.Context(), nil, dl, nil, config{DownloadWorkers: 1})
	a.disk = newDiskBudget(func() (int64, error) { return reviewDiskFloor + headroom, nil }, reviewDiskFloor)
	a.disk.timeout = 0
	return a
}

func diskReviewSingle(id string, seconds int) pendingURL {
	return pendingURL{URL: "https://youtu.be/" + id, Preview: mediaPreview{SourceID: id, Extractor: "youtube", Title: "Fixture", TrackCount: 1, DurationSeconds: seconds, direct: true}}
}

func diskReviewResultsBytes(t *testing.T, results []downloadResult) int64 {
	t.Helper()
	var bytes int64
	for _, result := range results {
		if result.FilePath != "" {
			info, err := os.Stat(result.FilePath)
			if err != nil {
				t.Fatal(err)
			}
			bytes += info.Size()
		}
	}
	return bytes
}

func TestDiskReviewLowSpaceOrdinaryRange(t *testing.T) {
	for _, tc := range []struct {
		name string
		item pendingURL
	}{
		{"single", diskReviewSingle("aaaaaaaaaaa", 1)},
		{"short_playlist", pendingURL{URL: reviewPlaylistURL, Delivery: "individual", RangeStart: 1, RangeEnd: 2, Preview: mediaPreview{TrackCount: 2, IsPlaylist: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, started := diskReviewYTDLP(t, "mp3", `printf audio > "$path"`)
			a := diskReviewApp(t, bin, -1)
			item := tc.item
			if batchedPlaylistDelivery(item, "mp3", "128") {
				t.Fatal("fixture is not on the ordinary range path")
			}
			results, err := a.runDownloadRangeQueuedWithPreview(t.Context(), item.URL, "mp3", "128", item.RangeStart, item.RangeEnd, item.Preview, nil, nil)
			defer a.downloader.clearSessions(results)
			bytes := diskReviewResultsBytes(t, results)
			if _, statErr := os.Stat(started); !os.IsNotExist(statErr) || bytes != 0 || !errors.Is(err, errDiskFull) {
				t.Fatalf("below floor: transfer started=%t, usable media=%d B, error=%v; want no transfer and insufficient space", statErr == nil, bytes, err)
			}
		})
	}
}

func TestDiskReviewUnknownSizeOrdinaryDownload(t *testing.T) {
	bin, started := diskReviewYTDLP(t, "mp3", `dd if=/dev/zero of="$path" bs=1024 count=9216 status=none; sleep 60`)
	a := diskReviewApp(t, bin, 8<<20)
	simulateMediaSpace(a, 8<<20)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	item := diskReviewSingle("aaaaaaaaaaa", 0)
	results, err := a.runDownloadRangeQueuedWithPreview(ctx, item.URL, "mp3", "128", 0, 0, item.Preview, nil, nil)
	defer a.downloader.clearSessions(results)
	if _, statErr := os.Stat(started); statErr != nil || len(results) != 0 || !errors.Is(err, errDiskFull) || ctx.Err() != nil {
		t.Fatalf("unknown-duration writer started=%t, results=%v, error=%v, parent=%v; want an in-flight disk stop", statErr == nil, results, err, ctx.Err())
	}
	if left, err := os.ReadDir(a.downloader.downloadDir); len(left) != 0 || err != nil {
		t.Fatalf("stopped writer left files behind: %v, %v", left, err)
	}
}

func diskReviewPlaylist() pendingURL {
	return pendingURL{URL: reviewPlaylistURL, Delivery: "individual", Preview: mediaPreview{TrackCount: 2, IsPlaylist: true, Tracks: []exportTrack{{Title: "A", Seconds: 1}, {Title: "B", Seconds: 1}}}}
}

func TestDiskReviewUnderestimatedReservedPart(t *testing.T) {
	bin, _ := diskReviewYTDLP(t, "mp3", reviewTrackBytes)
	// The two one-second previews fit the existing reservation (roughly 64 KiB
	// with the multiplier), but each actual write is 96 KiB.
	a := diskReviewApp(t, bin, 128<<10)
	simulateMediaSpace(a, 128<<10)
	var produced int64
	_, err := a.downloadPlaylistBatches(t.Context(), diskReviewPlaylist(), "mp3", "128", "en", nil, 2, func(_ context.Context, _ playlistPart, results []downloadResult) (deliveryReport, error) {
		defer a.downloader.clearSessions(results)
		produced += diskReviewResultsBytes(t, results)
		return deliveryReport{Delivered: len(results)}, nil
	})
	if produced > 128<<10 || !errors.Is(err, errDiskFull) {
		t.Fatalf("reserved part reached delivery with %d B and 131072 B available above floor; error=%v", produced, err)
	}
}

func TestDiskReviewConversionOverlap(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip(err)
	}
	fixture := t.TempDir()
	input := filepath.Join(fixture, "input.m4a")
	cmd := exec.CommandContext(t.Context(), ffmpeg, "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=445:sample_rate=44100:duration=4", "-b:a", "64k", input)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create local AAC fixture: %v: %s", err, out)
	}
	bin, _ := diskReviewYTDLP(t, "m4a", fmt.Sprintf(`cp -- %q "$path"`, input))
	const available = 184 << 10
	a := diskReviewApp(t, bin, available)
	logPath := filepath.Join(fixture, "overlap")
	// The monitor checks allocated blocks as well as simulated free space.
	// Stage FFmpeg output outside the monitored session so an early tick cannot
	// kill the wrapper before it records the sizes. Publish the MP3 while the
	// input is still live; either the monitor or the command boundary must stop it.
	simulateMediaSpace(a, available)
	a.downloader.ffmpegBin = filepath.Join(fixture, "ffmpeg")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
log=%q
input=''; prev=''
# Move the last argument (output path) to the front, preserving the rest.
remaining=$#
while [ "$remaining" -gt 1 ]; do
  if [ "$prev" = -i ]; then input="$1"; fi
  prev="$1"
  shift
  set -- "$@" "$prev"
  remaining=$((remaining - 1))
done
out="$1"; shift
%q "$@" "$log.mp3"
printf '%%s %%s\n' "$(wc -c < "$input")" "$(wc -c < "$log.mp3")" > "$log"
mv "$log.mp3" "$out"
`, logPath, ffmpeg)
	if err := os.WriteFile(a.downloader.ffmpegBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ffprobe, filepath.Join(fixture, "ffprobe")); err != nil {
		t.Fatal(err)
	}
	raw := "https://vk.ru/audio1_2"
	preview := mediaPreview{URL: raw, SourceID: "1_2", Extractor: "vk_music", TrackCount: 1, DurationSeconds: 1, probedAt: time.Now(), probe: &mediaInfo{ID: "1_2", Extractor: "vk_music", Duration: 1}}
	a.downloader.probeCache = newProbeJSONCache()
	a.downloader.probeCache.store(raw, []byte(`{"id":"1_2","extractor":"vk_music","duration":1}`), false)
	results, err := a.runDownloadRangeQueuedWithPreview(t.Context(), raw, "mp3", "320", 0, 0, preview, nil, nil)
	defer a.downloader.clearSessions(results)
	log, readErr := os.ReadFile(logPath)
	var source, output int64
	if n, scanErr := fmt.Sscan(string(log), &source, &output); readErr != nil || n != 2 || scanErr != nil {
		t.Fatalf("conversion fixture didn't observe FFmpeg output: read=%v scan=%v results=%+v err=%v", readErr, scanErr, results, err)
	}
	if source >= available || output >= available || source+output <= available {
		t.Fatalf("invalid fixture: source=%d output=%d available=%d", source, output, available)
	}
	if len(results) != 0 || !errors.Is(err, errDiskFull) {
		t.Fatalf("FFmpeg left %d B source + %d B output (%d B) live with %d B above floor; accepted %d B final media, error=%v", source, output, source+output, available, diskReviewResultsBytes(t, results), err)
	}
}

func diskReviewLiveAudio(root string) (int64, error) {
	var files []os.FileInfo
	var bytes int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || !(strings.HasSuffix(path, ".mp3") || strings.HasSuffix(path, ".m4a")) {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		info, err := entry.Info()
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, seen := range files {
			if os.SameFile(info, seen) {
				return nil
			}
		}
		files = append(files, info)
		bytes += info.Size()
		return nil
	})
	return bytes, err
}

func simulateMediaSpace(a *app, capacity int64) {
	a.disk.free = func() (int64, error) {
		used, err := diskReviewLiveAudio(a.downloader.downloadDir)
		return reviewDiskFloor + capacity - used, err
	}
}

func TestDiskReviewSharedCacheUploadKeepsCapacity(t *testing.T) {
	bin, _ := diskReviewYTDLP(t, "mp3", reviewTrackBytes)
	h := newBatchHarness(t)
	a := h.app
	a.downloader.bin = bin
	a.cfg.CacheChatID = -99
	const available = 128 << 10
	a.disk = newDiskBudget(nil, reviewDiskFloor)
	a.disk.timeout = 0
	simulateMediaSpace(a, available)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	var work sync.WaitGroup
	defer func() { cancel(); work.Wait() }()
	uploading, finishUpload := make(chan struct{}), make(chan struct{})
	original := a.bot.Client.(handlerClient).handler
	a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if filepath.Base(r.URL.Path) == "sendAudio" {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
				return
			}
			close(uploading)
			select {
			case <-finishUpload:
			case <-r.Context().Done():
				t.Error("cancelling one recipient stopped the shared upload")
				return
			case <-ctx.Done():
				return
			}
		}
		original.ServeHTTP(w, r)
	})}
	item := diskReviewSingle("aaaaaaaaaaa", 1)
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	work.Go(func() { _, err := a.ensureCachedAudio(firstCtx, item, "mp3", "128", nil); firstDone <- err })
	select {
	case <-uploading:
	case err := <-firstDone:
		t.Fatalf("upload didn't start: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	work.Go(func() {
		audio, err := a.ensureCachedAudio(ctx, item, "mp3", "128", nil)
		if err == nil && audio.FileID == "" {
			err = errors.New("shared upload lost the cached file ID")
		}
		secondDone <- err
	})
	key := downloadIdentity(item.URL, "mp3", "128")
	for {
		a.flights.mu.Lock()
		call := a.flights.m[key]
		joined := call != nil && call.refs == 2
		a.flights.mu.Unlock()
		if joined {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("second recipient did not join the cache flight")
		case <-time.After(time.Millisecond):
		}
	}
	cancelFirst()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("first recipient: %v", err)
	}
	if bytes, err := diskReviewLiveAudio(a.downloader.downloadDir); err != nil || bytes != 96<<10 {
		t.Fatalf("shared upload has %d B live after first recipient cancels; err=%v", bytes, err)
	}
	other := diskReviewSingle("bbbbbbbbbbb", 1)
	results, err := a.runDownloadRangeQueuedWithPreview(ctx, other.URL, "mp3", "128", 0, 0, other.Preview, nil, nil)
	bytes, scanErr := diskReviewLiveAudio(a.downloader.downloadDir)
	a.downloader.clearSessions(results)
	if bytes > available || scanErr != nil || !errors.Is(err, errDiskFull) {
		t.Errorf("unrelated request admitted during shared upload: %d B live with %d B available; scan=%v, download=%v", bytes, available, scanErr, err)
	}
	close(finishUpload)
	if err := <-secondDone; err != nil {
		t.Errorf("remaining cache recipient: %v", err)
	}
	if left, err := os.ReadDir(a.downloader.downloadDir); len(left) != 0 || err != nil || diskLeaseCount(a.disk) != 0 {
		t.Errorf("remaining cache request did not clean up: files=%v leases=%d error=%v", left, diskLeaseCount(a.disk), err)
	}
}

func TestDiskReviewSearchedTracklistPropagatesDiskError(t *testing.T) {
	h, p, _, _ := searchedDiskFixture(t, "D")
	for _, individual := range []bool{false, true} {
		results, err := h.app.downloadTracklistRangeWithCache(t.Context(), p.Preview.Tracks, "mp3", "320", "en", 1, 1, 1, nil, individual)
		if !errors.Is(err, errDiskFull) {
			t.Fatalf("lost disk stop: results=%+v err=%v", results, err)
		}
		if !individual {
			if len(results) != 0 {
				t.Fatalf("archive must stop on complete refusal: %+v", results)
			}
			continue
		}
		if len(results) != 1 || !results[0].diskFull || results[0].Position != 1 || results[0].Total != 1 || results[0].FilePath != "" {
			t.Fatalf("missing individual refusal: %+v", results)
		}
		report, err := h.app.sendResultsIndividuallyWithSummary(10, results, "mp3", "en", false)
		if err != nil || report.Delivered != 0 || report.Failed != 1 || report.Interrupted || len(h.snapshot()) != 0 {
			t.Fatalf("report=%+v err=%v", report, err)
		}
	}
}

func TestDiskReviewStaleIDPartialDelivery(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancel), func(t *testing.T) {
			h := newBatchHarness(t)
			h.app.cfg.BatchStreamResults = true
			var free atomic.Int64
			free.Store(reviewDiskFloor + 1<<20)
			h.app.disk = newDiskBudget(func() (int64, error) { return free.Load(), nil }, reviewDiskFloor)
			base := h.app.bot.Client.(handlerClient)
			var attempts int
			h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) == "sendAudio" {
					attempts++
					if attempts == 3 && cancel {
						h.app.mu.Lock()
						for _, active := range h.app.active {
							active.cancel()
						}
						h.app.mu.Unlock()
					}
					if attempts == 2 {
						free.Store(reviewDiskFloor - 1)
						fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"wrong file identifier"}`)
						return
					}
				}
				base.handler.ServeHTTP(w, r)
			})}
			pending := pendingURL{UserID: 10, ChatID: 10, Delivery: "individual"}
			ids := []string{"11", "12", "13"}
			if cancel {
				ids = append(ids, "14")
			}
			for _, id := range ids {
				cacheTrack(t, h.state, id, id)
				item := diskReviewSingle(id, 1)
				pending.Batch = append(pending.Batch, item.URL)
				pending.BatchPreviews = append(pending.BatchPreviews, item.Preview)
			}
			key, err := h.app.storeURL(pending)
			if err != nil {
				t.Fatal(err)
			}
			h.app.startDownload(10, 10, key, "mp3", "320", "en", nil)
			status := "partial"
			if cancel {
				status = "cancelled"
			}
			calls := checkDownloadOutcome(t, h, status, 2)
			if attempts != 3 || h.hasText(calls, "the server ran short of free disk space. tracks sent: 2. try downloading the rest later.") == cancel {
				t.Fatalf("disk stop during stale file retry: upload attempts=%d calls=%+v", attempts, calls)
			}
		})
	}
}

func TestDiskReviewArchiveWrite(t *testing.T) {
	h := newBatchHarness(t)
	dir := h.app.downloader.downloadDir
	var results []downloadResult
	for _, id := range []string{"aaaaaaaa", "bbbbbbbb"} {
		root := filepath.Join(dir, id)
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "track.mp3")
		if err := os.WriteFile(path, make([]byte, 48<<10), 0600); err != nil {
			t.Fatal(err)
		}
		// Simulate other recipients holding these inodes. Consuming our
		// copies won't make that space available while the ZIP grows.
		if err := os.Link(path, filepath.Join(t.TempDir(), "other-recipient.mp3")); err != nil {
			t.Fatal(err)
		}
		results = append(results, downloadResult{FilePath: path, Title: id, Session: id})
	}
	h.app.disk = newDiskBudget(func() (int64, error) {
		archives, err := filepath.Glob(filepath.Join(dir, "*", "*.zip"))
		free := int64(reviewDiskFloor + 64<<10)
		for _, path := range archives {
			free -= regularFileSize(path)
		}
		return free, err
	}, reviewDiskFloor)
	report, err := h.app.sendZIPArchives(t.Context(), 10, results, "mp3", "en", nil)
	if report.Delivered != 0 || !errors.Is(err, errDiskFull) || h.count("sendDocument", h.snapshot()) != 0 {
		t.Fatalf("over-budget ZIP was not stopped: report=%+v err=%v", report, err)
	}
	if left, err := os.ReadDir(dir); len(left) != 0 || err != nil || diskLeaseCount(h.app.disk) != 0 {
		t.Fatalf("disk stop left files=%v leases=%d error=%v", left, diskLeaseCount(h.app.disk), err)
	}
}

func TestDiskReviewFinalArchiveUploadUsesOnlyAllocatedSpace(t *testing.T) {
	h := newBatchHarness(t)
	dir := h.app.downloader.downloadDir
	session := "aabbccdd"
	root := filepath.Join(dir, session)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "track.mp3")
	if err := os.WriteFile(path, make([]byte, 64<<10), 0600); err != nil {
		t.Fatal(err)
	}
	budget := newDiskBudget(func() (int64, error) {
		files, err := filepath.Glob(filepath.Join(dir, "*", "*"))
		free := int64(reviewDiskFloor + 256<<10)
		for _, path := range files {
			free -= regularFileSize(path)
		}
		return free, err
	}, reviewDiskFloor)
	h.app.disk = budget
	lease, err := budget.acquire(t.Context(), 192<<10, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.release()
	lease.track(root)
	base := h.app.bot.Client.(handlerClient)
	h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if filepath.Base(r.URL.Path) == "sendDocument" {
			other, err := budget.reserve(t.Context(), 128<<10, false, nil)
			if err != nil {
				t.Errorf("the last archive still claimed unwritten bytes during its upload: %v", err)
			}
			other.release()
		}
		base.handler.ServeHTTP(w, r)
	})}
	result := downloadResult{FilePath: path, Title: "track", Session: session, disk: lease}
	if report, err := h.app.sendZIPArchives(lease.bind(t.Context()), 10, []downloadResult{result}, "mp3", "en", nil); err != nil || report.Delivered != 1 {
		t.Fatalf("archive delivery: report=%+v err=%v", report, err)
	}
}

func TestDiskReviewArchiveSamplesBeforeUnlink(t *testing.T) {
	h := newBatchHarness(t)
	dir := h.app.downloader.downloadDir
	session := "aabbccdd"
	root := filepath.Join(dir, session)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "track.mp3")
	if err := os.WriteFile(path, make([]byte, 64<<10), 0600); err != nil {
		t.Fatal(err)
	}
	budget := newDiskBudget(func() (int64, error) {
		files, err := filepath.Glob(filepath.Join(dir, "*", "*"))
		free := int64(reviewDiskFloor + 96<<10)
		for _, path := range files {
			free -= regularFileSize(path)
		}
		return free, err
	}, reviewDiskFloor)
	h.app.disk = budget
	// Simulate a part whose initial estimate was lower than its actual output.
	lease, err := budget.acquire(t.Context(), 16<<10, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.release()
	lease.track(root)
	result := downloadResult{FilePath: path, Title: "track", Session: session, disk: lease}
	report, err := h.app.sendZIPArchives(lease.bind(t.Context()), 10, []downloadResult{result}, "mp3", "en", nil)
	if report.Delivered != 0 || !errors.Is(err, errDiskFull) || h.count("sendDocument", h.snapshot()) != 0 {
		t.Fatalf("archive went out after the source/ZIP overlap breached the floor: report=%+v err=%v", report, err)
	}
}

func TestDiskReviewAlreadyWrittenBytesCountOnce(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "audio.mp3")
	budget := newDiskBudget(func() (int64, error) { return 1000<<10 - regularFileSize(file), nil }, 100<<10)
	budget.timeout = 0
	work, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), budget), dir, 600<<10)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if err := os.WriteFile(file, make([]byte, 500<<10), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkpointDiskWrite(work); err != nil {
		t.Fatal(err)
	}
	second, err := budget.acquire(t.Context(), 300<<10, nil)
	if err != nil {
		t.Fatalf("300 KiB should fit: free 500 - unspent 100 - new 300 = floor 100; got %v", err)
	}
	second.release()
	clone := t.TempDir()
	if err := os.Link(file, filepath.Join(clone, "audio.mp3")); err != nil {
		t.Fatal(err)
	}
	diskScopeFrom(work).lease.track(clone)
	if lease, err := budget.acquire(t.Context(), 301<<10, nil); !errors.Is(err, errDiskFull) {
		lease.release()
		t.Fatalf("a second hard link falsely created room: %v", err)
	}
}

func TestDiskReviewCleanupFailureKeepsReservation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged user to provoke a directory unlink failure")
	}
	bin, _ := diskReviewYTDLP(t, "mp3", `printf audio > "$path"`)
	a := diskReviewApp(t, bin, 128<<10)
	simulateMediaSpace(a, 128<<10)
	var leftover string
	var retained []downloadResult
	var cleanupErr error
	_, err := a.downloadPlaylistBatches(t.Context(), diskReviewPlaylist(), "mp3", "128", "en", nil, 2, func(_ context.Context, _ playlistPart, results []downloadResult) (deliveryReport, error) {
		if len(results) != 2 || results[0].FilePath == "" {
			return deliveryReport{}, fmt.Errorf("fixture produced %+v", results)
		}
		leftover, retained = results[0].FilePath, results
		dir := filepath.Dir(leftover)
		if err := os.Chmod(dir, 0o500); err != nil {
			return deliveryReport{}, err
		}
		t.Cleanup(func() {
			if err := os.Chmod(dir, 0o700); err != nil && !os.IsNotExist(err) {
				t.Error(err)
			}
			a.downloader.clearSessions(results)
		})
		a.downloader.clearSessions(results)
		_, cleanupErr = os.Stat(leftover)
		return deliveryReport{Delivered: len(results)}, nil
	})
	if err != nil || cleanupErr != nil {
		t.Fatalf("fixture did not leave the intended file behind: %v %v", err, cleanupErr)
	}
	if diskLeaseCount(a.disk) != 1 {
		t.Fatalf("lost the lease for %s after cleanup failed", filepath.Base(leftover))
	}
	if lease, err := a.disk.acquire(t.Context(), 128<<10, nil); !errors.Is(err, errDiskFull) {
		lease.release()
		t.Fatalf("residual media was not charged: %v", err)
	}
	if err := os.Chmod(filepath.Dir(leftover), 0o700); err != nil {
		t.Fatal(err)
	}
	a.downloader.clearSessions(retained)
	lease, err := a.disk.acquire(t.Context(), 128<<10, nil)
	if err != nil {
		t.Fatalf("no capacity after verified cleanup: %v", err)
	}
	lease.release()
	if got := diskLeaseCount(a.disk); got != 0 {
		t.Fatalf("leases after reclamation: %d", got)
	}
}
