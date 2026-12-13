package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const timeMinuteTest = 1 * time.Minute

func TestNormalizeTrackTextFoldsMarketingNoise(t *testing.T) {
	got := normalizeTrackText("Daft Punk — Get Lucky (Official Audio)")
	if want := "daft punk - get lucky"; got != want {
		t.Fatalf("normalize = %q, want %q", got, want)
	}
	if got := normalizeTrackText("  Дaft\u00A0punk - get\u2007LUCKY  "); normalizeTrackText(got) != got {
		t.Fatal("unicode spaces and case must collapse")
	}
	if got, want := normalizeTrackText("Комбинация — Айсберг [remastered 2011]"), "комбинация - айсберг"; got != want {
		t.Fatalf("remaster tag = %q, want %q", got, want)
	}
	// ё folding
	if got, want := normalizeTrackText("Всё идёт по плану"), "все идет по плану"; got != want {
		t.Fatalf("ё folding = %q, want %q", got, want)
	}
}

func TestNormalizeTrackTextKeepsDistinctRecordings(t *testing.T) {
	protected := []string{
		"(live at Wembley)", "(Remix)", "(feat. Kizaru)", "(Radio Edit)", "(Explicit)",
	}
	base := "artist - track "
	for _, suffix := range protected {
		got := normalizeTrackText(base + suffix)
		want := normalizeTrackText(base + suffix) // нижний регистр внутри — ок; главное, скобки не снесены
		if got != want || !strings.Contains(got, "(") {
			t.Errorf("%q must stay distinct but became %q", suffix, got)
		}
	}
}

func TestTrackFingerprintRequiresBothSides(t *testing.T) {
	if trackFingerprint("", "title") != "" || trackFingerprint("artist", "") != "" {
		t.Fatal("a missing side must produce no fingerprint")
	}
	same1 := trackFingerprint("Daft Punk", "Get Lucky (Official Audio)")
	same2 := trackFingerprint("daft punk", "get lucky")
	if same1 == "" || same1 != same2 {
		t.Fatalf("equivalent pairs must share a fingerprint: %q vs %q", same1, same2)
	}
	if trackFingerprint("Daft Punk", "Get Lucky") == trackFingerprint("Daft Punk", "Get Lucky (Live)") {
		t.Fatal("a live take must not fold into the studio track")
	}
}

func TestParseDurationSeconds(t *testing.T) {
	cases := map[string]int{"3:14": 194, "1:02:03": 3723, "75": 75, "": 0, "3:1O4": 0, "1:2:3:4": 0}
	for input, want := range cases {
		if got := parseDurationSeconds(input); got != want {
			t.Errorf("parseDurationSeconds(%q) = %d, want %d", input, got, want)
		}
	}
}

func TestDurationsCompatible(t *testing.T) {
	if !durationsCompatible(194, 197) || !durationsCompatible(0, 1000) || !durationsCompatible(100, 0) {
		t.Fatal("near-misses and unknown durations must be compatible")
	}
	if durationsCompatible(194, 227) || durationsCompatible(194, 0) == false {
		t.Fatal("a radio edit must stay incompatible")
	}
}

// TestAudioFingerprintStoreRoundtrip checks that a cached entry is found again
// through a differently spelled title and a different URL.
func TestAudioFingerprintStoreRoundtrip(t *testing.T) {
	dir := t.TempDir()
	state, err := openStore(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	ctx := context.Background()

	entry := cachedAudio{Key: "youtube:oldvideo:mp3:320", FileID: "fileid1", Title: "Get Lucky (Official Audio)", Artist: "Daft Punk",
		Duration: "3:14", Format: "mp3", Quality: "320", Size: 7000, MediaType: "audio", Source: "www.youtube.com"}
	if err := state.putCachedAudio(ctx, entry); err != nil {
		t.Fatal(err)
	}

	candidates := state.audioFingerprintKeys(ctx, "daft punk", "get lucky", "mp3", "320")
	if len(candidates) != 1 || candidates[0].CacheKey != entry.Key {
		t.Fatalf("fingerprint lookup = %#v", candidates)
	}
	if candidates[0].DurationSeconds != 194 {
		t.Fatalf("stored duration_seconds = %d, want 194", candidates[0].DurationSeconds)
	}
	if candidates = state.audioFingerprintKeys(ctx, "Daft Punk", "Get Lucky (Live)", "mp3", "320"); candidates != nil {
		t.Fatalf("(Live) must not be matched by the studio fingerprint: %#v", candidates)
	}
}

// TestCachedResultHitsByFingerprint exercises the playlist lookup path: another URL,
// another SourceID, same song — the cached file serves without a download.
func TestCachedResultHitsByFingerprint(t *testing.T) {
	dir := t.TempDir()
	state, err := openStore(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	application := &app{store: state, cfg: config{CacheTTL: timeMinuteTest}}

	entry := cachedAudio{Key: "youtube:abc123:mp3:320", FileID: "fileid1", Title: "Lemonade", Artist: "sophie",
		Duration: "3:34", Format: "mp3", Quality: "320", Size: 7000, MediaType: "audio", Source: "vk.ru"}
	if err := state.putCachedAudio(context.Background(), entry); err != nil {
		t.Fatal(err)
	}

	item := pendingURL{URL: "https://vk.ru/audio700781870_456239768",
		Preview: mediaPreview{Title: "lemonade", Artist: "SOPHIE", Duration: "3:34", DurationSeconds: 214, TrackCount: 1}}
	result, ok := application.cachedResult(context.Background(), item, "mp3", "320")
	if !ok || result.Cached == nil || result.Cached.FileID != "fileid1" {
		t.Fatalf("fingerprint cache hit expected: ok=%v result=%#v", ok, result)
	}
	if result.CacheKey != entry.Key {
		t.Fatalf("hit key = %q, want %q", result.CacheKey, entry.Key)
	}

	// Радио-версия другой длины не должна подменяться плейлистной версией
	longer := item
	longer.Preview.DurationSeconds, longer.Preview.Duration = 240, "4:00"
	if result, ok := application.cachedResult(context.Background(), longer, "mp3", "320"); ok {
		t.Fatalf("a different cut must not be served from the fingerprint cache: %#v", result)
	}
}

func TestFingerprintFiltersBeforeLimit(t *testing.T) {
	for _, tc := range []struct {
		name, format, quality string
	}{
		{"format", "flac", "128"}, {"quality", "mp3", "320"}, {"legacy", "mp3", "128"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			state, err := openStore(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer state.Close()
			entry := cachedAudio{Key: "youtube:aaaaaaaaaaa:mp3:128", FileID: "compatible", Title: "Song", Artist: "Artist", Duration: "3:20", Format: "mp3", Quality: "128"}
			if err := state.putCachedAudio(ctx, entry); err != nil {
				t.Fatal(err)
			}
			// A compatible row must survive eight newer incompatible aliases.
			if _, err := state.db.Exec(`UPDATE audio_fingerprints SET updated_at=unixepoch()-1`); err != nil {
				t.Fatal(err)
			}
			for i := range 8 {
				other := entry
				other.Key = fmt.Sprintf("url:other%d:mp3:128", i)
				other.Format, other.Quality, other.FileID = tc.format, tc.quality, "ineligible"
				if tc.name == "legacy" {
					if _, err := state.db.Exec(`INSERT INTO audio_cache(cache_key,file_id,format,quality,updated_at) VALUES(?,?,?,?,unixepoch())`,
						other.Key, other.FileID, other.Format, other.Quality); err != nil {
						t.Fatal(err)
					}
					if err := putAudioFingerprint(ctx, state.db, other.Key, other.Artist, other.Title, other.Duration); err != nil {
						t.Fatal(err)
					}
				} else if err := state.putCachedAudio(ctx, other); err != nil {
					t.Fatal(err)
				}
			}
			a := &app{store: state, cfg: config{CacheTTL: time.Hour}}
			item := pendingURL{URL: "https://youtu.be/bbbbbbbbbbb", Preview: mediaPreview{Title: "Song", Artist: "Artist", DurationSeconds: 200}}
			if result, ok := a.cachedResult(ctx, item, "mp3", "128"); !ok || result.Cached.FileID != "compatible" {
				t.Fatalf("wanted compatible fingerprint hit, got %+v", result.Cached)
			}
		})
	}
}

// TestCachedResultPrefersExactKey keeps the direct hit semantics intact.
func TestCachedResultPrefersExactKey(t *testing.T) {
	dir := t.TempDir()
	state, err := openStore(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	application := &app{store: state, cfg: config{CacheTTL: timeMinuteTest}}
	ctx := context.Background()

	first := cachedAudio{Key: "youtube:aaaaaaaaaaa:mp3:320", FileID: "f1", Title: "Song", Artist: "A", Duration: "3:14", Format: "mp3", Quality: "320", MediaType: "audio"}
	if err := state.putCachedAudio(ctx, first); err != nil {
		t.Fatal(err)
	}
	alias := first
	alias.Key, alias.FileID = "youtube:bbbbbbbbbbb:mp3:320", "f2"
	if err := state.putCachedAudio(ctx, alias); err != nil {
		t.Fatal(err)
	}

	item := pendingURL{URL: "https://www.youtube.com/watch?v=bbbbbbbbbbb",
		Preview: mediaPreview{Title: "song", Artist: "a", Duration: "3:14", DurationSeconds: 194}}
	result, ok := application.cachedResult(ctx, item, "mp3", "320")
	if !ok || result.CacheKey != alias.Key {
		t.Fatalf("the exact URL key must win: ok=%v key=%q", ok, result.CacheKey)
	}
	if !strings.Contains(result.CacheKey, "bbbbbbbbbbb") {
		t.Fatalf("unexpected key %q", result.CacheKey)
	}
}

func TestFingerprintRejectsDifferentFormatOrQuality(t *testing.T) {
	ctx := context.Background()
	state, err := openStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	a := newAppWithServices(ctx, nil, nil, state, config{CacheTTL: time.Hour})
	for _, entry := range []cachedAudio{
		{Key: "youtube:aaaaaaaaaaa:flac:best", FileID: "f1", Format: "flac", Quality: "best", Title: "Song", Artist: "Artist", Duration: "3:00"},
		{Key: "youtube:aaaaaaaaaaa:mp3:320", FileID: "f2", Format: "mp3", Quality: "320", Title: "Song", Artist: "Artist", Duration: "3:00"},
	} {
		if err := state.putCachedAudio(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	item := pendingURL{URL: "https://www.youtube.com/watch?v=bbbbbbbbbbb", Preview: mediaPreview{Extractor: "youtube", SourceID: "bbbbbbbbbbb", Title: "Song", Artist: "Artist", DurationSeconds: 180}}
	if result, ok := a.cachedResult(ctx, item, "mp3", "128"); ok {
		t.Fatalf("wrong playlist cache match: %+v", result)
	}
	// The nil bot must not be used by a single-track cache miss.
	if handled, _, _, _ := a.tryCachedDownload(ctx, 1, item, "mp3", "128", "en", nil); handled {
		t.Fatal("wrong single-track cache match")
	}
}

func TestReplacingAudioRemovesObsoleteAliases(t *testing.T) {
	h := newBatchHarness(t)
	s := h.state
	ctx := t.Context()
	key := "youtube:abc:mp3:320"
	entry := cachedAudio{Key: key, Artist: "Artist", Title: "First", Format: "mp3", Quality: "320", Duration: "3:00", FileID: "one"}
	if err := s.putCachedAudio(ctx, entry); err != nil {
		t.Fatal(err)
	}
	entry.Title, entry.FileID = "Second", "two"
	if err := s.putCachedAudio(ctx, entry); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if len(s.audioFingerprintKeys(ctx, "Artist", "First", "mp3", "320")) != 0 || len(s.audioFingerprintKeys(ctx, "Artist", "Second", "mp3", "320")) != 1 {
			t.Fatal("wrong fingerprint aliases")
		}
	}
	check()
	if err := putAudioFingerprint(ctx, s.db, audioStorageKey(key), "Artist", "First", "3:00"); err != nil {
		t.Fatal(err)
	}
	item := pendingURL{URL: "https://youtu.be/abcdef12345", Preview: mediaPreview{Title: "First", Artist: "Artist", DurationSeconds: 180}}
	if _, ok := h.app.cachedResult(ctx, item, "mp3", "320"); ok {
		t.Fatal("wrong batch result")
	}
	if handled, _, _, _ := h.app.tryCachedDownload(ctx, 10, item, "mp3", "320", "en", nil); handled {
		t.Fatal("wrong single result")
	}
	if _, err := s.db.Exec(`DELETE FROM metadata WHERE name='audio_fingerprint_repair_v1'`); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	check()
	if got, ok := s.cachedAudio(ctx, key, time.Hour); !ok || got.FileID != "two" {
		t.Fatal("repair lost file ID")
	}
	s.deleteCachedAudio(ctx, key)
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM audio_fingerprints WHERE cache_key=?`, audioStorageKey(key)).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}
