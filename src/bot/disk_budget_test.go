package main

import (
	"archive/zip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func diskLeaseCount(b *diskBudget) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.leases)
}

func TestDiskBudgetWaitsForReleasedSpace(t *testing.T) {
	budget := newDiskBudget(func() (int64, error) { return 1000, nil }, 200)
	budget.poll = time.Millisecond
	first, err := budget.acquire(context.Background(), 600, nil)
	if err != nil {
		t.Fatal(err)
	}
	var waited atomic.Int32
	acquired := make(chan error, 1)
	go func() {
		release, err := budget.acquire(context.Background(), 300, func() { waited.Add(1) })
		release.release()
		acquired <- err
	}()
	select {
	case err := <-acquired:
		t.Fatalf("second batch did not wait for space: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	first.release()
	first.release()
	if err := <-acquired; err != nil {
		t.Fatal(err)
	}
	if waited.Load() != 1 {
		t.Fatalf("waiting was reported %d times", waited.Load())
	}
	if got := diskLeaseCount(budget); got != 0 {
		t.Fatalf("leases=%d after every release", got)
	}
}

func TestDiskBudgetGivesUpAndHonoursCancellation(t *testing.T) {
	budget := newDiskBudget(func() (int64, error) { return 100, nil }, 50)
	budget.poll, budget.timeout = time.Millisecond, 20*time.Millisecond
	if _, err := budget.acquire(context.Background(), 60, nil); !errors.Is(err, errDiskFull) {
		t.Fatalf("err=%v", err)
	}
	budget.timeout = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := budget.acquire(ctx, 60, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	unreadable := newDiskBudget(func() (int64, error) { return 0, errors.New("statfs") }, 50)
	if lease, err := unreadable.acquire(context.Background(), 60, nil); lease != nil || !errors.Is(err, errDiskFull) {
		t.Fatalf("admitted with unreadable free space: lease=%v err=%v", lease, err)
	}
	var none *diskBudget
	if lease, err := none.acquire(context.Background(), 60, nil); err != nil || lease != nil {
		t.Fatalf("nil budget: lease=%v err=%v", lease, err)
	}
}

func TestDiskBudgetConcurrentClaims(t *testing.T) {
	budget := newDiskBudget(func() (int64, error) { return 1000, nil }, 100)
	type outcome struct {
		lease *diskLease
		err   error
	}
	start, results := make(chan struct{}), make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			lease, err := budget.reserve(t.Context(), 500, false, nil)
			results <- outcome{lease, err}
		}()
	}
	close(start)
	var admitted int
	for range 2 {
		result := <-results
		defer result.lease.release()
		if result.err == nil {
			admitted++
		} else if !errors.Is(result.err, errDiskFull) {
			t.Errorf("unexpected rejection: %v", result.err)
		}
	}
	if admitted != 1 {
		t.Fatalf("%d requests admitted for the same 900 bytes", admitted)
	}
}

func TestDiskBudgetGrowthPreservesOtherClaims(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "audio.part")
	budget := newDiskBudget(func() (int64, error) {
		info, err := os.Stat(file)
		if os.IsNotExist(err) {
			return 200 << 10, nil
		}
		if err != nil {
			return 0, err
		}
		return 200<<10 - info.Size(), nil
	}, 100<<10)
	first, err := budget.reserve(t.Context(), 20<<10, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := budget.reserve(t.Context(), 50<<10, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.release()
	other, finishOther, err := monitorDiskWrite(second.bind(t.Context()), t.TempDir(), 50<<10)
	if err != nil {
		t.Fatal(err)
	}
	defer finishOther()
	ctx, finish, err := monitorDiskWrite(first.bind(t.Context()), dir, 20<<10)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	// The owner leaving must not drop the initial claim of a live writer.
	first.release()
	if extra, err := budget.reserve(t.Context(), 31<<10, false, nil); !errors.Is(err, errDiskFull) {
		extra.release()
		t.Fatalf("writer lost its headroom when its owner left: %v", err)
	}
	for _, tc := range []struct {
		bytes int
		want  error
	}{{40 << 10, nil}, {56 << 10, errDiskFull}} {
		resumeDiskWrite(ctx)
		if err := os.WriteFile(file, make([]byte, tc.bytes), 0600); err != nil {
			t.Fatal(err)
		}
		if got := checkpointDiskWrite(ctx); !errors.Is(got, tc.want) {
			t.Fatalf("sample at %d bytes: got %v, want %v", tc.bytes, got, tc.want)
		}
	}
	if !errors.Is(context.Cause(ctx), errDiskFull) || t.Context().Err() != nil || other.Err() != nil {
		t.Fatalf("disk stop did not stay with the writer: cause=%v parent=%v other=%v", context.Cause(ctx), t.Context().Err(), other.Err())
	}
}

func TestPlaylistZIPBatchSizeFollowsFormatWeight(t *testing.T) {
	for _, test := range []struct {
		format, quality string
		want            int
	}{
		{"mp3", "320", 50},
		{"mp3", "128", 50},
		{"m4a", "best", 50},
		{"flac", "best", 24},
	} {
		if got := playlistZIPBatchSize(test.format, test.quality); got != test.want {
			t.Errorf("%s:%s batch=%d, want %d", test.format, test.quality, got, test.want)
		}
	}
	pending := pendingURL{URL: "https://www.youtube.com/playlist?list=PL", RangeStart: 1, RangeEnd: 30, Delivery: "zip", Preview: mediaPreview{IsPlaylist: true, TrackCount: 30}}
	if batchedPlaylistDelivery(pending, "mp3", "320") || !batchedPlaylistDelivery(pending, "flac", "best") {
		t.Fatal("30 tracks are one MP3 archive but two FLAC batches")
	}
}

func TestEstimateSelectionUsesKnownLengths(t *testing.T) {
	preview := mediaPreview{IsPlaylist: true, TrackCount: 3, Tracks: []exportTrack{{Title: "a", Seconds: 60}, {Title: "b"}, {Title: "c", Seconds: 120}}}
	want := estimateAudioSize(60, "mp3", "320") + estimateAudioSize(averageTrackSeconds, "mp3", "320")
	if got := estimateSelectionBytes(preview, 1, 2, "mp3", "320"); got != want {
		t.Fatalf("estimate=%d, want %d", got, want)
	}
	pending := pendingURL{RangeStart: 1, RangeEnd: 200, Preview: mediaPreview{IsPlaylist: true, TrackCount: 394}}
	flac := selectionEstimate(pending, "flac", "best", "en")
	if !strings.Contains(flac, "FLAC") || !strings.Contains(flac, "200") || !strings.Contains(flac, "MP3 320") {
		t.Fatalf("flac estimate=%q", flac)
	}
	if mp3 := selectionEstimate(pending, "mp3", "320", "en"); strings.Count(mp3, "MP3 320") != 1 {
		t.Fatalf("mp3 estimate=%q", mp3)
	}
}

func TestCreateZIPConsumesPackedTracks(t *testing.T) {
	dir := t.TempDir()
	var results []downloadResult
	for _, name := range []string{"one", "two"} {
		path := filepath.Join(dir, name+".mp3")
		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		results = append(results, downloadResult{FilePath: path, Title: name})
	}
	// Repeated aliases can point at the same local file. Consume it only
	// after its final archive entry has been written.
	results = append(results, results[0])
	archive := filepath.Join(dir, "batch.zip")
	if err := createZIP(archive, results, true); err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		if _, err := os.Stat(result.FilePath); !os.IsNotExist(err) {
			t.Fatalf("%s is still on disk: %v", result.FilePath, err)
		}
	}
	reader, err := zip.OpenReader(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if len(reader.File) != 3 {
		t.Fatalf("archive holds %d files", len(reader.File))
	}
}

func TestPlaylistStopsWhenDiskStaysFull(t *testing.T) {
	bin, _ := fakeSearchYTDLP(t)
	telegram := &exportTelegram{}
	application := newExportTestApp(t, telegram)
	downloadDir := t.TempDir()
	application.downloader = &downloader{downloadDir: downloadDir, bin: bin, maxFileSize: maxFileSize, maxPlaylistTracks: maxPlaylistTracks}
	application.cfg.MaxFileSize, application.cfg.MaxPlaylistTracks = maxFileSize, maxPlaylistTracks
	application.disk = newDiskBudget(func() (int64, error) { return 1 << 20, nil }, 1<<30)
	application.disk.poll, application.disk.timeout = time.Millisecond, 10*time.Millisecond
	tracks := []exportTrack{{Artist: "A", Title: "One"}, {Artist: "B", Title: "Two"}}
	pending := pendingURL{ChatID: 10, UserID: 10, Delivery: "zip", Preview: mediaPreview{IsPlaylist: true, TrackCount: len(tracks), Tracks: tracks, Extractor: tracklistExtractor}}
	report, err := application.downloadAndSendPlaylistZIPs(context.Background(), 10, pending, "mp3", "320", "en", nil)
	if !errors.Is(err, errDiskFull) || report.Delivered != 0 {
		t.Fatalf("report=%#v err=%v", report, err)
	}
	for _, call := range telegram.snapshot() {
		if call.method == "sendDocument" {
			t.Fatal("an archive was sent without disk space")
		}
	}
	if left, err := os.ReadDir(downloadDir); err != nil || len(left) != 0 {
		t.Fatalf("files left on disk: %v %v", left, err)
	}
}

func TestDiskRefineGrantFromYouTubeMetadata(t *testing.T) {
	const floor = 1 << 30
	for _, tc := range []struct {
		name   string
		free   int64
		fields string
		want   int64
		reject bool
	}{
		{"long", floor + 2<<30, "14400:838860800", 838860800 + estimateTrackBytes(14400, "mp3", "128"), false},
		{"too little", floor + 512<<20, "14400:838860800", 0, true},
		{"unknown input", floor + 256<<20, "3600.1:NA", 2 * estimateTrackBytes(3601, "mp3", "128"), false},
		{"bad", floor + 256<<20, "NaN:1", 1 << 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newDiskBudget(func() (int64, error) { return tc.free, nil }, floor)
			ctx, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), b), t.TempDir(), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			e := newDownloadEvents(ctx, []string{"--audio-format", "mp3", "--audio-quality", "128K"})
			stream := e.stream()
			for _, part := range []string{mediaEventPrefix + "spa", "ce:" + tc.fields + "\n"} {
				_, _ = stream.Write([]byte(part))
			}
			b.mu.Lock()
			got := diskScopeFrom(ctx).lease.limit
			b.mu.Unlock()
			if err := finish(); errors.Is(err, errDiskFull) != tc.reject || (!tc.reject && got != tc.want) {
				t.Fatalf("limit=%d err=%v", got, err)
			}
			if t.Context().Err() != nil {
				t.Fatal("cancelled parent")
			}
		})
	}
	b := newDiskBudget(func() (int64, error) { return 901 << 20, nil }, floor)
	if _, _, err := monitorDiskWrite(withDiskBudget(t.Context(), b), t.TempDir(), 1); !errors.Is(err, errDiskFull) {
		t.Fatal(err)
	}
}
