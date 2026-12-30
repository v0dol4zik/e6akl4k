package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestProbeJSONCacheStoreGet(t *testing.T) {
	cache := newProbeJSONCache()
	if got := cache.get("https://vk.ru/x"); got != nil {
		t.Fatalf("empty cache returned %#v", got)
	}
	cache.store(" https://vk.ru/x ", []byte(`{"id":"1"}`), false)
	if got := string(cache.get("https://vk.ru/x")); got != `{"id":"1"}` {
		t.Fatalf("get = %q", got)
	}
}

func TestProbeJSONCacheTTLAndLimits(t *testing.T) {
	cache := newProbeJSONCache()
	cache.store("url", []byte("data"), false)
	cache.mu.Lock()
	entry := cache.entries["url"]
	entry.at = time.Now().Add(-probeJSONTTL - time.Minute)
	cache.entries["url"] = entry
	cache.mu.Unlock()
	if got := cache.get("url"); got != nil {
		t.Fatalf("expired entry must not be returned: %q", got)
	}
	cache.store("url", []byte("data"), false)
	cache.mu.Lock()
	if _, ok := cache.entries["url"]; !ok {
		cache.mu.Unlock()
		t.Fatal("fresh entry must be kept")
	}
	cache.mu.Unlock()

	tooBig := make([]byte, (4<<20)+1)
	cache.store("big", tooBig, false)
	if got := cache.get("big"); got != nil {
		t.Fatal("oversized dumps must be skipped")
	}
}

func TestMaybeCacheProbeJSONKeepsSinglesOnly(t *testing.T) {
	d := &downloader{probeCache: newProbeJSONCache()}
	d.maybeCacheProbeJSON("https://vk.ru/audio1_2", &mediaInfo{ID: "1_2", Type: "video"}, []byte(`{"id":"1_2"}`), false)
	if d.freshProbeJSON("https://vk.ru/audio1_2") == nil {
		t.Fatal("a single-track dump must be cached")
	}

	d.maybeCacheProbeJSON("https://vk.ru/audio_playlist1_2", &mediaInfo{ID: "pl", Type: "playlist", Entries: []*mediaInfo{{ID: "a"}}}, []byte(`{"id":"pl"}`), false)
	if d.freshProbeJSON("https://vk.ru/audio_playlist1_2") != nil {
		t.Fatal("playlist dumps must not be cached")
	}

	d.maybeCacheProbeJSON("https://example.com/x", &mediaInfo{Type: "video"}, []byte(`{}`), false)
	if d.freshProbeJSON("https://example.com/x") != nil {
		t.Fatal("a dump without an ID is useless for --load-info")
	}
}

func TestProbeJSONDownloaded(t *testing.T) {
	dir := t.TempDir()
	if probeJSONDownloaded(filepath.Join(dir, "missing.json")) {
		t.Fatal("no manifest means nothing was downloaded")
	}
	manifest := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"id":"abc","title":"T"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !probeJSONDownloaded(manifest) {
		t.Fatal("a manifest with an entry means the fast pass worked")
	}
	if err := os.WriteFile(manifest, []byte(``), 0o600); err != nil {
		t.Fatal(err)
	}
	if probeJSONDownloaded(manifest) {
		t.Fatal("an empty manifest means the fast pass produced nothing")
	}
}

func TestProbeJSONCacheEvictionKeepsRoom(t *testing.T) {
	cache := newProbeJSONCache()
	for i := 0; i < probeCacheSize+8; i++ {
		cache.store("url"+string(rune('a'+i)), []byte("d"), false)
	}
	cache.mu.Lock()
	count := len(cache.entries)
	cache.mu.Unlock()
	if count > probeCacheSize {
		t.Fatalf("cache must stay capped: %d entries", count)
	}
}

func TestProbeCacheKeepsReusableEntriesOnRefresh(t *testing.T) {
	d := downloader{probeCache: newProbeJSONCache()}
	info := &mediaInfo{ID: "id", Type: "video"}
	for i := range probeCacheSize {
		d.maybeCacheProbeJSON("https://soundcloud.com/test/"+strconv.Itoa(i), info, []byte("old"), false)
	}
	const first = "https://soundcloud.com/test/0"
	const refresh = "https://soundcloud.com/test/1"
	d.maybeCacheProbeJSON("  "+refresh+" ", info, []byte("updated"), true)
	for _, url := range []string{"https://youtu.be/aaaaaaaaaaa", "https://www.youtube.com/watch?v=aaaaaaaaaaa", "https://music.youtube.com/watch?v=aaaaaaaaaaa"} {
		d.maybeCacheProbeJSON(url, info, []byte("not reused"), false)
		if d.freshProbeJSON(url) != nil {
			t.Errorf("unnecessary probe dump: %s", url)
		}
	}
	if hit := d.probeCache.getEntry(refresh); !hit.fallback || string(hit.raw) != "updated" {
		t.Fatal("refresh not retained")
	}
	if string(d.freshProbeJSON(first)) != "old" || len(d.probeCache.entries) != probeCacheSize {
		t.Fatal("a useful probe was evicted")
	}
}
