package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestYouTubeProfile(t *testing.T) {
	const prefix = mediaEventPrefix + "profile:"
	const ok = prefix + "2:1:68:3:2:11:17\n"
	msg, got := splitSearchProfile("warning\n" + ok + "failure")
	if msg != "warning\nfailure" || got == nil || got.requests != 2 || got.repeated != 1 || got.http != 68*time.Millisecond || got.reads != 3 || got.values != 2 || got.deno != 11*time.Millisecond || got.pot != 17*time.Millisecond {
		t.Fatal(msg, got)
	}
	if lines := strings.Join(got.lines("en"), " "); strings.Contains(lines, "calls:") {
		t.Fatalf("invented count for legacy event: %s", lines)
	}
	for _, bad := range []string{
		ok + ok,
		prefix + "private",
		prefix + "2:2:0:0:0:0:0",
		prefix + "0:0:42:0:0:0:0",
		prefix + "1:0:1:3:4:0:0",
		prefix + "1:0:0:0:0:-1:0",
		prefix + "1:0:0:0:0:86400000:0",
		prefix + "0:0:0:0:0:88:0:1",
		prefix + "0:0:0:0:0:88:0:0:0",
		prefix + "0:0:0:0:0:22:0:1:23",
		prefix + "0:0:0:0:0:22:0:2:5",
		prefix + "0:0:0:0:0:22:0:10001:5",
	} {
		if msg, p := splitSearchProfile("failure\n" + bad); msg != "failure\n" || p != nil {
			t.Errorf("unexpected diagnostic %q %+v", msg, p)
		}
	}
	for _, events := range [][]string{{"block:20:30"}, {"block:20:180", "block:20:180"}, {"block:NA:200"}, {"block:202:0"}} {
		r := captureTimings(t)
		e := newDownloadEvents(t.Context(), nil)
		e.event(mediaEventPrefix + "transfer")
		e.event(mediaEventPrefix + `stream:null:"opus"`)
		e.event(mediaEventPrefix + "downloading:100:0.2")
		for _, raw := range events {
			e.event(mediaEventPrefix + raw)
		}
		e.transferDetails(time.Second, "0.4")
		for len(r.samples) > 0 {
			if s := (<-r.samples).Stage; s == "transfer_headers" || s == "transfer_body" {
				t.Errorf("attributed ambiguous %v to %s", events, s)
			}
		}
	}
}

// A flat playlist can skip pre_process entirely. Use the real plugin loader,
// two data: requests and a local extractor; never submit a search to YouTube.
func TestSearchProfileOffline(t *testing.T) {
	bin, err := exec.LookPath("yt-dlp")
	if err != nil {
		t.Skip("requires yt-dlp")
	}
	t.Setenv("REAL_YT_DLP", bin)
	dir := t.TempDir()
	ext := filepath.Join(dir, "fixture", "yt_dlp_plugins", "extractor")
	if err := os.MkdirAll(ext, 0700); err != nil {
		t.Fatal(err)
	}
	const fixture = `from yt_dlp.extractor.common import InfoExtractor
class LocalProfileIE(InfoExtractor):
    _VALID_URL = r'localprofile:(?P<id>\d+)'
    def _real_extract(self, url):
        for _ in range(2):
            with self._downloader.urlopen('data:text/plain,synthetic-test') as response:
                response.read()
        return self.playlist_result([self.url_result('https://example.invalid/', video_id='abcdefghijk', video_title='Synthetic')], '0')
`
	if err := os.WriteFile(filepath.Join(ext, "offline.py"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	d := &downloader{bin: filepath.Join(dir, "fixture.sh"), pluginDir: dir, downloadDir: t.TempDir()}
	if err := os.WriteFile(d.bin, []byte(`#!/bin/bash
set -eu
[[ ${!#} == ytsearch*:Synthetic ]]
exec "$REAL_YT_DLP" "${@:1:$#-2}" --proxy '' -- localprofile:0
`), 0700); err != nil {
		t.Fatal(err)
	}
	a := newApp(t.Context(), nil, d)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for _, cold := range []bool{true, false} {
		op := newMediaOperation("single")
		got, err := a.runRankedLookup(withMediaOperation(ctx, op), "Synthetic", 0)
		if err != nil || len(got) != 1 || got[0].SourceID != "abcdefghijk" {
			t.Fatalf("unexpected result: %+v %v", got, err)
		}
		p := op.branch().searchProfile.Load()
		if (p != nil) != cold || cold && (p.requests != 2 || p.repeated != 1 || strings.Contains(strings.Join(p.lines("en"), " "), "synthetic-test")) {
			t.Fatalf("cold=%t profile=%+v", cold, p)
		}
		if files, err := os.ReadDir(d.downloadDir); err != nil || len(files) != 0 {
			t.Fatal(files, err)
		}
	}
}

func TestAlbumDenoStats(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	a.cfg.AdminIDs = map[int64]bool{10: true}
	a.setLang(10, "en")
	op := newMediaOperation("playlist")
	op.configure(reusableAlbum(), "mp3", "best")
	ctx := withMediaOperation(t.Context(), op)
	r := captureTimings(t)
	var wg sync.WaitGroup
	for _, profile := range []string{"0:0:0:0:0:120:0:2:81", "0:0:0:0:0:95:0:1:95", "0:0:0:0:0:199:0", "0:0:0:0:0:0:0:0:0", "invalid"} {
		wg.Go(func() {
			e := newDownloadEvents(ctx, []string{"--print", extractMetadataTemplate})
			for _, marker := range []string{"ready", "metadata", "profile:" + profile, "selected", "transfer"} {
				e.event(mediaEventPrefix + marker)
			}
		})
	}
	wg.Wait()
	a.finishMedia(ctx, 10, "youtube", true)
	for len(r.samples) > 0 {
		h.state.recordMediaStage(t.Context(), <-r.samples)
	}
	h.snapshot()
	a.handleMessage(lastfmCommand(10, "/perf last"))
	report := h.snapshot()
	if len(report) != 1 || !strings.Contains(report[0].text, "Deno · calls: 3 · longest: 95ms") || strings.Contains(report[0].text, "414ms") {
		t.Fatalf("album stats: %+v", report)
	}
	if op.branch().albumDeno.Load() != nil {
		t.Fatal("a second selection inherited the first Deno profile")
	}
}
