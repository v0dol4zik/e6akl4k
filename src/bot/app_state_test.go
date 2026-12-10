package main

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func newCacheTestApp(t *testing.T) (*app, *store) {
	t.Helper()
	state, err := openStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	return newAppWithServices(context.Background(), nil, nil, state, config{}), state
}

// cacheBookkeepingOK reports whether the eviction order holds every cached key
// exactly once and no stale keys survive.
func cacheBookkeepingOK[K comparable, V any](c fifoCache[K, V]) bool {
	if len(c.order) != len(c.entries) {
		return false
	}
	seen := make(map[K]bool, len(c.order))
	for _, key := range c.order {
		if seen[key] {
			return false
		}
		if _, ok := c.entries[key]; !ok {
			return false
		}
		seen[key] = true
	}
	return true
}

func TestUserLangCacheStaysBounded(t *testing.T) {
	application := newAppWithServices(context.Background(), nil, nil, nil, config{})
	for id := int64(1); id <= maxStoredEntries+50; id++ {
		application.setLang(id, "en")
	}
	if got := len(application.userLang.entries); got != maxStoredEntries {
		t.Fatalf("cached languages=%d, want %d", got, maxStoredEntries)
	}
	if !cacheBookkeepingOK(application.userLang) {
		t.Fatal("eviction bookkeeping must stay consistent")
	}
}

func TestUserLangCacheEvictsOldest(t *testing.T) {
	application := newAppWithServices(context.Background(), nil, nil, nil, config{})
	for id := int64(1); id <= maxStoredEntries+1; id++ {
		application.setLang(id, "en")
	}
	if _, ok := application.userLang.get(1); ok {
		t.Fatal("the first cached language must be evicted first")
	}
	if application.userLang.order[0] != 2 {
		t.Fatalf("eviction order front=%v, want 2", application.userLang.order[0])
	}
	if _, ok := application.userLang.get(maxStoredEntries + 1); !ok {
		t.Fatal("the newest cached language must survive")
	}
}

func TestUserLangCacheUpdateKeepsSingleOrderEntry(t *testing.T) {
	application := newAppWithServices(context.Background(), nil, nil, nil, config{})
	application.setLang(1, "en")
	application.setLang(2, "en")
	application.setLang(1, "ru")
	if got := len(application.userLang.order); got != 2 {
		t.Fatalf("order entries=%d, want 2: updating a user must not duplicate its entry", got)
	}
	// One new key over the capacity must evict user 1: the update kept it oldest.
	for id := int64(3); id <= maxStoredEntries+1; id++ {
		application.setLang(id, "en")
	}
	if _, ok := application.userLang.get(1); ok {
		t.Fatal("updated entry must keep its original eviction position")
	}
	if _, ok := application.userLang.get(2); !ok {
		t.Fatal("newer entry must not be evicted before its turn")
	}
	if !cacheBookkeepingOK(application.userLang) {
		t.Fatal("eviction bookkeeping must stay consistent")
	}
}

func TestEvictedLanguageReloadsFromSQLite(t *testing.T) {
	application, state := newCacheTestApp(t)
	const userID = int64(1)
	application.setLang(userID, "en")
	for id := int64(2); id <= maxStoredEntries+1; id++ {
		application.setLang(id, "en")
	}
	if _, ok := application.userLang.get(userID); ok {
		t.Fatal("entry must be evicted before the reload check")
	}
	if lang, ok := application.getLang(userID); !ok || lang != "en" {
		t.Fatalf("evicted language must reload from SQLite: lang=%q ok=%v", lang, ok)
	}
	if _, ok := application.userLang.get(userID); !ok {
		t.Fatal("reloaded entry must be cached again")
	}
	if lang, ok := state.language(context.Background(), userID); !ok || lang != "en" {
		t.Fatalf("eviction must not touch the SQLite record: lang=%q ok=%v", lang, ok)
	}
}

func TestEvictedTransientLanguageResolvesAgain(t *testing.T) {
	application := newAppWithServices(context.Background(), nil, nil, nil, config{})
	user := &tgbotapi.User{ID: 1, LanguageCode: "en"}
	if lang := application.observeLanguage(user, false, true); lang != "en" {
		t.Fatalf("transient language=%q, want en", lang)
	}
	for id := int64(2); id <= maxStoredEntries+1; id++ {
		application.setLang(id, "ru")
	}
	if _, ok := application.userLang.get(1); ok {
		t.Fatal("transient entry must be evicted with the rest")
	}
	if _, ok := application.getLang(1); ok {
		t.Fatal("an evicted transient entry must not surface stale data")
	}
	if lang := application.observeLanguage(user, false, false); lang != "en" {
		t.Fatalf("language after eviction=%q, want en resolved from Telegram metadata", lang)
	}
}

func TestUserPrefCacheStaysBounded(t *testing.T) {
	application := newAppWithServices(context.Background(), nil, nil, nil, config{})
	for id := int64(1); id <= maxStoredEntries+50; id++ {
		if err := application.setPreference(id, "mp3", "320"); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(application.userPref.entries); got != maxStoredEntries {
		t.Fatalf("cached preferences=%d, want %d", got, maxStoredEntries)
	}
	if !cacheBookkeepingOK(application.userPref) {
		t.Fatal("eviction bookkeeping must stay consistent")
	}
}

func TestUserPrefCacheEvictsOldest(t *testing.T) {
	application := newAppWithServices(context.Background(), nil, nil, nil, config{})
	for id := int64(1); id <= maxStoredEntries+1; id++ {
		if err := application.setPreference(id, "mp3", "320"); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := application.userPref.get(1); ok {
		t.Fatal("the first cached preference must be evicted first")
	}
	if application.userPref.order[0] != 2 {
		t.Fatalf("eviction order front=%v, want 2", application.userPref.order[0])
	}
	if _, ok := application.userPref.get(maxStoredEntries + 1); !ok {
		t.Fatal("the newest cached preference must survive")
	}
}

func TestUserPrefCacheUpdateKeepsSingleOrderEntry(t *testing.T) {
	application := newAppWithServices(context.Background(), nil, nil, nil, config{})
	if err := application.setPreference(1, "mp3", "320"); err != nil {
		t.Fatal(err)
	}
	if err := application.setPreference(2, "flac", "best"); err != nil {
		t.Fatal(err)
	}
	if err := application.setPreference(1, "mp3", "128"); err != nil {
		t.Fatal(err)
	}
	if got := len(application.userPref.order); got != 2 {
		t.Fatalf("order entries=%d, want 2: updates and hits must not duplicate entries", got)
	}
	if _, _, ok := application.getPreference(1); !ok {
		t.Fatal("cache hit must return the updated preference")
	}
	if got := len(application.userPref.order); got != 2 {
		t.Fatalf("order entries=%d, want 2 after a cache hit", got)
	}
	// One new key over the capacity must evict user 1: the update kept it oldest.
	for id := int64(3); id <= maxStoredEntries+1; id++ {
		if err := application.setPreference(id, "mp3", "320"); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := application.userPref.get(1); ok {
		t.Fatal("updated entry must keep its original eviction position")
	}
	if _, ok := application.userPref.get(2); !ok {
		t.Fatal("newer entry must not be evicted before its turn")
	}
	if !cacheBookkeepingOK(application.userPref) {
		t.Fatal("eviction bookkeeping must stay consistent")
	}
}

func TestEvictedPreferenceReloadsFromSQLite(t *testing.T) {
	application, state := newCacheTestApp(t)
	const userID = int64(1)
	if err := application.setPreference(userID, "flac", "best"); err != nil {
		t.Fatal(err)
	}
	for id := int64(2); id <= maxStoredEntries+1; id++ {
		if err := application.setPreference(id, "mp3", "320"); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := application.userPref.get(userID); ok {
		t.Fatal("entry must be evicted before the reload check")
	}
	if format, quality, ok := application.getPreference(userID); !ok || format != "flac" || quality != "best" {
		t.Fatalf("evicted preference must reload from SQLite: %q/%q ok=%v", format, quality, ok)
	}
	if !cacheBookkeepingOK(application.userPref) {
		t.Fatal("eviction bookkeeping must stay consistent after the reload")
	}
	if format, quality, ok := state.userPreference(context.Background(), userID); !ok || format != "flac" || quality != "best" {
		t.Fatalf("eviction must not touch the SQLite record: %q/%q ok=%v", format, quality, ok)
	}
}

func TestSetPreferenceDBFailureKeepsBookkeeping(t *testing.T) {
	application, state := newCacheTestApp(t)
	if err := application.setPreference(1, "mp3", "320"); err != nil {
		t.Fatal(err)
	}
	state.Close() // force setUserPreference to fail
	if err := application.setPreference(1, "flac", "best"); err == nil {
		t.Fatal("a failed database write must return an error")
	}
	if _, ok := application.userPref.get(1); ok {
		t.Fatal("a failed database write must remove the cached entry")
	}
	if len(application.userPref.order) != 0 || len(application.userPref.entries) != 0 {
		t.Fatalf("bookkeeping after the failed write: order=%d entries=%d, want 0/0",
			len(application.userPref.order), len(application.userPref.entries))
	}
}

func TestPreferenceReinsertAfterDBFailureRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	state, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	application := newAppWithServices(context.Background(), nil, nil, state, config{})
	if err := application.setPreference(1, "mp3", "320"); err != nil {
		t.Fatal(err)
	}
	state.Close()
	if err := application.setPreference(1, "flac", "best"); err == nil {
		t.Fatal("a failed database write must return an error")
	}
	reopened, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	application.store = reopened
	if err := application.setPreference(1, "flac", "best"); err != nil {
		t.Fatal(err)
	}
	if _, ok := application.userPref.get(1); !ok {
		t.Fatal("reinserted preference must be cached")
	}
	if got := len(application.userPref.order); got != 1 {
		t.Fatalf("order entries=%d, want 1 after removal and reinsertion", got)
	}
	if format, quality, ok := application.getPreference(1); !ok || format != "flac" || quality != "best" {
		t.Fatalf("reinserted preference=%q/%q ok=%v", format, quality, ok)
	}
	if !cacheBookkeepingOK(application.userPref) {
		t.Fatal("eviction bookkeeping must stay consistent after reinsertion")
	}
}

func TestUserPrefCacheConcurrentAccess(t *testing.T) {
	application, state := newCacheTestApp(t)
	var wg sync.WaitGroup
	for worker := 0; worker < 16; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				// A shared id range with collisions across workers, wide enough to
				// cross the capacity: concurrent misses, hits and evictions.
				id := int64((worker*7 + i*13) % (maxStoredEntries + 100))
				if i%2 == 0 {
					_ = application.setPreference(id, "mp3", "320")
				} else {
					application.getPreference(id)
				}
			}
		}(worker)
	}
	wg.Wait()
	if got := len(application.userPref.entries); got > maxStoredEntries {
		t.Fatalf("cached preferences=%d exceeds the capacity %d", got, maxStoredEntries)
	}
	if !cacheBookkeepingOK(application.userPref) {
		t.Fatal("eviction bookkeeping must stay consistent under concurrency")
	}
	_ = state
}

func TestUserLangCacheConcurrentAccess(t *testing.T) {
	application := newAppWithServices(context.Background(), nil, nil, nil, config{})
	var wg sync.WaitGroup
	for worker := 0; worker < 16; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			user := &tgbotapi.User{LanguageCode: "en"}
			for i := 0; i < 300; i++ {
				id := int64((worker*7 + i*13) % (maxStoredEntries + 100))
				user.ID = id
				if i%2 == 0 {
					application.setLang(id, "en")
				} else {
					application.getLang(id)
					application.observeLanguage(user, false, true)
				}
			}
		}(worker)
	}
	wg.Wait()
	if got := len(application.userLang.entries); got > maxStoredEntries {
		t.Fatalf("cached languages=%d exceeds the capacity %d", got, maxStoredEntries)
	}
	if !cacheBookkeepingOK(application.userLang) {
		t.Fatal("eviction bookkeeping must stay consistent under concurrency")
	}
}
