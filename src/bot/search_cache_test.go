package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"musicbot/src/internal/queue"
)

// A real subprocess, but no network or access to provider credentials.
func searchFixture(t *testing.T, script string) (*downloader, func() int) {
	t.Helper()
	dir := t.TempDir()
	bin, log := filepath.Join(dir, "search"), filepath.Join(dir, "log")
	tool := `#!/bin/sh
set -eu
for target do :; done
echo call >> "` + log + `"
` + script + `
printf '%s' '{"entries":[{"id":"aaaaaaaaaaa","title":"Track","uploader":"Artist","duration":180},{"id":"bbbbbbbbbbb","title":"Track","uploader":"Artist","duration":300}]}'
`
	if err := os.WriteFile(bin, []byte(tool), 0700); err != nil {
		t.Fatal(err)
	}
	return &downloader{bin: bin, downloadDir: dir}, func() int {
		b, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(b), "call\n")
	}
}

func TestSearchCacheRankAndAdmission(t *testing.T) {
	d, calls := searchFixture(t, "")
	a := newApp(t.Context(), nil, d)
	a.lookups = queue.NewGate(1, 0)
	first, err := a.runRankedLookup(t.Context(), "Artist Track", 180)
	if err != nil || len(first) != 2 || first[0].SourceID != "aaaaaaaaaaa" {
		t.Fatalf("first: %+v %v", first, err)
	}
	first[0].Title = "mutated"
	first[1].UserID = 42
	first[1].operation = newMediaOperation("single")
	second, err := a.runRankedLookup(t.Context(), " artist   TRACK ", 300)
	if err != nil || len(second) != 2 || second[0].SourceID != "bbbbbbbbbbb" || second[0].UserID != 0 || second[0].operation != nil || second[1].Title != "Track" {
		t.Fatalf("independent ranking: %+v %v", second, err)
	}
	if calls() != 1 {
		t.Errorf("same search started %d extractors, want 1", calls())
	}
	_, release, err := a.lookups.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	results, hint := a.inlineLookup(t.Context(), "Artist Track", "")
	if len(results) != 2 || hint != "inline_switch_pm" {
		t.Errorf("warm inline blocked by full queue: %v %q", results, hint)
	}
	if _, err := a.runRankedLookup(t.Context(), "Artist Track!", 0); !errors.Is(err, queue.ErrFull) {
		t.Fatalf("different query bypassed the gate: %v", err)
	}
	if _, hint := a.inlineLookup(t.Context(), "other title", ""); hint != "inline_hint_busy" {
		t.Errorf("cold inline hint: %s", hint)
	}
}

func TestSearchCacheSharesBeforeQueue(t *testing.T) {
	d, calls := searchFixture(t, "")
	a := newApp(t.Context(), nil, d)
	a.lookups = queue.NewGate(1, 1)
	_, release, err := a.lookups.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	go func() { _, err := a.runRankedLookup(ctx, "Artist Track", 0); first <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, waiting, _ := a.lookups.Snapshot()
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("search not queued")
		}
		time.Sleep(time.Millisecond)
	}
	follower := make(chan string, 1)
	op := newMediaOperation("inline")
	go func() {
		_, hint := a.inlineLookup(withMediaOperation(t.Context(), op), "Artist Track", "")
		follower <- hint
	}()
	flights := &a.searches.flights
	for {
		flights.mu.Lock()
		call := flights.m[searchKey("Artist Track")]
		joined := call != nil && call.refs == 2
		flights.mu.Unlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second caller did not join queued search")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	release()
	if hint := <-follower; hint != "inline_switch_pm" || calls() != 1 || op.searchAttempts.Load() != 1 {
		t.Fatalf("remaining caller: hint=%q calls=%d attempts=%d", hint, calls(), op.searchAttempts.Load())
	}
}

func TestSearchCacheExpiryAndBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c searchCache
		page := searchPage{videos: []searchVideo{{id: "aaaaaaaaaaa"}}}
		c.put("oldest", page)
		time.Sleep(time.Second)
		for i := range searchCacheSize {
			c.put(strconv.Itoa(i), page)
		}
		if _, ok := c.get("oldest"); ok || len(c.entries) != searchCacheSize {
			t.Fatal("oldest page not evicted at capacity")
		}
		time.Sleep(searchCacheTTL - time.Millisecond)
		if _, ok := c.get("0"); !ok {
			t.Fatal("expired prematurely")
		}
		time.Sleep(time.Millisecond)
		if _, ok := c.get("0"); ok {
			t.Fatal("read must not extend TTL")
		}
	})
}

func TestSearchCacheNeverReusesFailure(t *testing.T) {
	for name, script := range map[string]string{
		"provider":   `exit 1`,
		"malformed":  `echo '{'; exit 0`,
		"empty":      `echo '{"entries":[]}'; exit 0`,
		"restricted": `echo '{"entries":[{"id":"ccccccccccc","availability":"private"}]}'; exit 0`,
	} {
		t.Run(name, func(t *testing.T) {
			d, calls := searchFixture(t, `if [ ! -e "$0.attempt" ]; then touch "$0.attempt"; `+script+`; fi`)
			a := newApp(t.Context(), nil, d)
			if _, err := a.runRankedLookup(t.Context(), "Artist Track", 0); err == nil {
				t.Fatal("unexpected success")
			}
			for range 2 {
				if got, err := a.runRankedLookup(t.Context(), "Artist Track", 0); err != nil || len(got) != 2 {
					t.Fatalf("retry: %+v %v", got, err)
				}
			}
			if calls() != 2 {
				t.Fatalf("calls=%d, want failure + success", calls())
			}
		})
	}
}

func TestSearchCacheRelaxedQuery(t *testing.T) {
	d, calls := searchFixture(t, `case "$target" in *typo) echo '{"entries":[]}'; exit 0;; esac`)
	a := newApp(t.Context(), nil, d)
	for range 2 {
		got, err := a.runRankedLookup(t.Context(), "Artist Track typo", 0)
		if err != nil || len(got) != 2 || got[0].Match != "exact" {
			t.Fatalf("relaxed ranking: %+v %v", got, err)
		}
	}
	if calls() != 2 {
		t.Fatalf("calls=%d, want original and shortened query once", calls())
	}
}

func TestSearchCacheLastCancellationReleasesSlot(t *testing.T) {
	d, calls := searchFixture(t, `if [ ! -e "$0.attempt" ]; then touch "$0.attempt"; exec sleep 15; fi`)
	a := newApp(t.Context(), nil, d)
	a.lookups = queue.NewGate(1, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := a.runRankedLookup(ctx, "query", 0); done <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(d.bin + ".attempt"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("subprocess not started")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("orphaned search worker")
	}
	if active, queued, _ := a.lookups.Snapshot(); active != 0 || queued != 0 {
		t.Fatal("leaked a lookup slot")
	}
	if _, err := a.runRankedLookup(t.Context(), "query", 0); err != nil || calls() != 2 {
		t.Fatalf("retry: %v, calls=%d", err, calls())
	}
	if _, err := a.runRankedLookup(ctx, "query", 0); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled caller received cached results")
	}
}

func TestSearchCacheAcrossInlineLinkAndTracklist(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	d, calls := searchFixture(t, "")
	a.downloader = d
	a.lookups = queue.NewGate(1, 0)
	link := "https://open.spotify.com/track/42xMecWO2yqJzGxiAbHcKN"
	api := &exportAPIClient{responses: map[string]string{"open.spotify.com/oembed?url=" + url.QueryEscape(link): `{"title":"Track","author_name":"Artist"}`}}
	api.install(t)
	if got, hint := a.inlineLookup(t.Context(), link, link); len(got) != 2 || hint != "inline_switch_pm" {
		t.Fatalf("nested gate for metadata link: %s", hint)
	}
	cacheTrack(t, h.state, "bbbbbbbbbbb", "Track")
	_, release, err := a.lookups.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	track := exportTrack{Artist: "Artist", Title: "Track", Seconds: 300}
	got, err := a.prepareTracklistTrack(t.Context(), track, "mp3", "320", "en", true, &trackAdmission{})
	if err != nil || got.Cached == nil || got.CacheKey != "youtube:bbbbbbbbbbb:mp3:320" || calls() != 1 {
		t.Fatalf("tracklist: %+v %v calls=%d", got, err, calls())
	}
}

func TestSearchCachePersonalButtonsAndPerf(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	d, calls := searchFixture(t, `echo '{"entries":[{"id":"aaaaaaaaaaa","title":"Track","url":"https://invalid.example/private?sig=secret"},{"id":"zzzzzzzzzzz","availability":"subscriber_only"}]}'; exit 0`)
	a.downloader = d
	a.cfg.AdminIDs = map[int64]bool{10: true}
	recorder := &mediaMetricsRecorder{samples: make(chan mediaStageSample, 80)}
	previous := activeMediaRecorder.Swap(recorder)
	defer activeMediaRecorder.Store(previous)
	msg := batchMessage("Artist Track")
	msg.From.ID, msg.Chat.ID = 11, 11
	a.handlePrivateSearch(msg, msg.Text, "en")
	key := h.pendingKey(t)
	first, ok := a.getURL(key, 11, 11)
	if !ok {
		t.Fatal("missing first selection")
	}
	a.handlePrivateSearch(batchMessage(msg.Text), msg.Text, "en")
	if calls() != 1 || len(a.urlOrder) != 2 {
		t.Fatalf("calls=%d, selections=%d", calls(), len(a.urlOrder))
	}
	if _, ok := a.getURL(key, 10, 10); ok {
		t.Fatal("cross-user button")
	}
	second, ok := a.getURL(a.urlOrder[1], 10, 10)
	if !ok || second.operation.id == first.operation.id || second.URL != "https://www.youtube.com/watch?v=aaaaaaaaaaa" {
		t.Fatalf("non-personal or non-canonical: %+v", second)
	}
	op := second.operation
	op.configure(second, "mp3", "best")
	a.finishMedia(withMediaOperation(t.Context(), op), 10, "youtube", true)
	for len(recorder.samples) > 0 {
		h.state.recordMediaStage(t.Context(), <-recorder.samples)
	}
	h.snapshot()
	for lang, want := range map[string]string{"ru": "поиск из кэша", "en": "cached search"} {
		a.setLang(10, lang)
		a.handleMessage(lastfmCommand(10, "/perf last"))
		report := h.snapshot()
		if len(report) != 1 || !strings.Contains(report[0].text, want) || !strings.Contains(report[0].text, map[string]string{"ru": "попыток поиска · 0", "en": "search attempts · 0"}[lang]) || strings.Contains(report[0].text, msg.Text) || strings.Contains(report[0].text, "\nиз кэша\n") || strings.Contains(report[0].text, "cache hit") {
			t.Fatalf("search hit reported as audio hit: %+v", report)
		}
	}
}
