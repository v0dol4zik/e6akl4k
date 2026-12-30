package main

import (
	"errors"
	"strings"
	"time"

	"musicbot/src/internal/locale"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type userPreference struct {
	Format  string
	Quality string
}

var errInvalidDownloadOption = errors.New("недопустимый формат или качество")

type languagePreference struct {
	lang      string
	automatic bool
	persisted bool
}

// fifoCache is a bounded map that evicts the oldest inserted key once it holds
// more than maxStoredEntries entries, like the pending URL cache. Setting an
// existing key only replaces its value: user IDs are reusable keys, so updates
// and reinsertions must not add a second, newer eviction slot. It is not safe
// for concurrent use; callers guard it with their own mutex.
type fifoCache[K comparable, V any] struct {
	entries map[K]V
	order   []K
}

func (c *fifoCache[K, V]) get(key K) (V, bool) {
	value, ok := c.entries[key]
	return value, ok
}

func (c *fifoCache[K, V]) set(key K, value V) {
	if c.entries == nil {
		c.entries = make(map[K]V)
	}
	if _, exists := c.entries[key]; !exists {
		c.order = append(c.order, key)
	}
	c.entries[key] = value
	for len(c.order) > maxStoredEntries {
		delete(c.entries, c.order[0])
		c.order = c.order[1:]
	}
}

func (c *fifoCache[K, V]) delete(key K) {
	if _, exists := c.entries[key]; !exists {
		return
	}
	delete(c.entries, key)
	for i, ordered := range c.order {
		if ordered == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}

func (a *app) readLanguageLocked(userID int64) (languagePreference, bool) {
	pref, ok := a.userLang.get(userID)
	if !ok && a.store != nil {
		if pref, ok = a.store.languagePreference(a.ctx, userID); ok {
			a.cacheLanguageLocked(userID, pref)
		}
	}
	return pref, ok
}

func (a *app) getLang(userID int64) (string, bool) {
	a.langMu.Lock()
	defer a.langMu.Unlock()
	pref, ok := a.readLanguageLocked(userID)
	return pref.lang, ok
}

func (a *app) langOrDefault(userID int64) string {
	if lang, ok := a.getLang(userID); ok {
		return lang
	}
	return locale.Default
}

// New users use their Telegram language; English is the fallback for an
// unsupported or unknown language. An absent tag retains the last locale.
func telegramLanguage(tag, last string) string {
	tag = strings.ToLower(strings.TrimSpace(tag))
	if tag == "" {
		if _, ok := locale.Languages[last]; ok {
			return last
		}
		return "en"
	}
	base, _, _ := strings.Cut(strings.ReplaceAll(tag, "_", "-"), "-")
	if _, ok := locale.Languages[base]; ok {
		return base
	}
	return "en"
}

// Remember a new preference in SQLite only for a private interaction. Inline
// and group users should not become private broadcast recipients by searching.
func (a *app) observeLanguage(user *tgbotapi.User, private, rememberTransient bool) string {
	if user == nil {
		return locale.Default
	}
	a.langMu.Lock()
	defer a.langMu.Unlock()
	pref, known := a.readLanguageLocked(user.ID)
	if known && !pref.automatic {
		return pref.lang
	}
	lang := telegramLanguage(user.LanguageCode, pref.lang)
	if pref.persisted && pref.lang == lang {
		return lang
	}
	next := languagePreference{lang: lang, automatic: true}
	if a.store != nil && (private || pref.persisted) {
		if err := a.store.saveLanguage(a.ctx, user.ID, lang, true); err == nil {
			next.persisted = true
		}
	}
	if private || rememberTransient || next.persisted {
		a.cacheLanguageLocked(user.ID, next)
	}
	return lang
}

func (a *app) setLang(userID int64, lang string) {
	a.setLanguagePreference(userID, lang, false)
}

func (a *app) useTelegramLanguage(user *tgbotapi.User) string {
	a.langMu.Lock()
	defer a.langMu.Unlock()
	pref, _ := a.readLanguageLocked(user.ID)
	lang := telegramLanguage(user.LanguageCode, pref.lang)
	a.saveLanguageLocked(user.ID, lang, true)
	return lang
}

func (a *app) setLanguagePreference(userID int64, lang string, auto bool) {
	a.langMu.Lock()
	defer a.langMu.Unlock()
	a.saveLanguageLocked(userID, lang, auto)
}

func (a *app) saveLanguageLocked(userID int64, lang string, auto bool) {
	pref := languagePreference{lang: lang, automatic: auto}
	if a.store != nil {
		pref.persisted = a.store.saveLanguage(a.ctx, userID, lang, auto) == nil
	}
	a.cacheLanguageLocked(userID, pref)
}

func (a *app) cacheLanguageLocked(userID int64, pref languagePreference) {
	a.userLang.set(userID, pref)
}

// getPreference returns the user's default download format and quality.
// ok is false when the user should be asked every time.
func (a *app) getPreference(userID int64) (string, string, bool) {
	a.mu.Lock()
	pref, cached := a.userPref.get(userID)
	a.mu.Unlock()
	if !cached && a.store != nil {
		format, quality, _ := a.store.userPreference(a.ctx, userID)
		pref = userPreference{Format: format, Quality: quality}
		a.mu.Lock()
		a.userPref.set(userID, pref)
		a.mu.Unlock()
	}
	if pref.Format == "" || !validDownloadOption(pref.Format, pref.Quality) {
		return "", "", false
	}
	return pref.Format, pref.Quality, true
}

// setPreference stores the default download option; an empty format means "ask each time".
func (a *app) setPreference(userID int64, format, quality string) error {
	if format != "" && !validDownloadOption(format, quality) {
		return errInvalidDownloadOption
	}
	if format == "" {
		quality = ""
	}
	a.mu.Lock()
	a.userPref.set(userID, userPreference{Format: format, Quality: quality})
	a.mu.Unlock()
	if a.store != nil {
		if err := a.store.setUserPreference(a.ctx, userID, format, quality); err != nil {
			a.mu.Lock()
			a.userPref.delete(userID)
			a.mu.Unlock()
			return err
		}
	}
	return nil
}

func (a *app) getURL(key string, userID, chatID int64) (pendingURL, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	request, ok := a.urls[key]
	if !ok || request.UserID != userID || request.ChatID != chatID || time.Now().After(request.ExpiresAt) {
		if ok && time.Now().After(request.ExpiresAt) {
			a.removeURLLocked(key)
		}
		return pendingURL{}, false
	}
	return request, true
}

func (a *app) setURLRange(key string, userID, chatID int64, start, end int) (pendingURL, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	request, ok := a.urls[key]
	if !ok || request.UserID != userID || request.ChatID != chatID || time.Now().After(request.ExpiresAt) {
		if ok && time.Now().After(request.ExpiresAt) {
			a.removeURLLocked(key)
		}
		return pendingURL{}, false
	}
	if request.RangeStart != 0 {
		return pendingURL{}, false
	}
	request.RangeStart, request.RangeEnd = start, end
	a.urls[key] = request
	return request, true
}

func (p pendingURL) exceedsPlaylistLimit(limit int) bool {
	return p.Preview.IsPlaylist && len(p.Batch) == 0 && selectedTrackCount(p) > limit
}

func (a *app) setURLDelivery(key string, userID, chatID int64, delivery string) (pendingURL, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	request, ok := a.urls[key]
	if !ok || request.UserID != userID || request.ChatID != chatID || time.Now().After(request.ExpiresAt) {
		if ok && time.Now().After(request.ExpiresAt) {
			a.removeURLLocked(key)
		}
		return pendingURL{}, false
	}
	if request.exceedsPlaylistLimit(a.cfg.MaxPlaylistTracks) {
		return pendingURL{}, false
	}
	request.Delivery = delivery
	a.urls[key] = request
	return request, true
}

func (a *app) isDownloading(userID int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeUser[userID]
}

func (a *app) beginUserDownload(userID int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.activeUser[userID] {
		return false
	}
	a.activeUser[userID] = true
	return true
}

func (a *app) finishUserDownload(userID int64) {
	a.mu.Lock()
	delete(a.activeUser, userID)
	a.mu.Unlock()
}

func (a *app) storeURL(request pendingURL) (string, error) {
	key, err := randomID()
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if request.ExpiresAt.IsZero() {
		request.ExpiresAt = time.Now().Add(pendingURLTTL)
	}
	a.urls[key] = request
	a.urlOrder = append(a.urlOrder, key)
	for len(a.urlOrder) > maxStoredEntries {
		a.removeURLLocked(a.urlOrder[0])
		a.urlOrder = a.urlOrder[1:]
	}
	return key, nil
}

// Consuming, cancelling or evicting a selection invalidates its outstanding
// feedback even if the same key is subsequently restored by another attempt.
func (a *app) removeURLLocked(key string) {
	if f := a.urls[key].feedback; f != nil {
		f.cancel()
	}
	delete(a.urls, key)
}

func (a *app) popURL(key string, userID, chatID int64) (pendingURL, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	request, ok := a.urls[key]
	if !ok || request.UserID != userID || request.ChatID != chatID || time.Now().After(request.ExpiresAt) {
		if ok && time.Now().After(request.ExpiresAt) {
			a.removeURLLocked(key)
		}
		return pendingURL{}, false
	}
	a.removeURLLocked(key)
	request.feedback = nil
	return request, true
}

func (a *app) restoreURL(key string, request pendingURL) {
	a.mu.Lock()
	if _, exists := a.urls[key]; !exists && time.Now().Before(request.ExpiresAt) {
		a.urls[key] = request
	}
	a.mu.Unlock()
}

func (a *app) getActiveDownload(key string, userID, chatID int64) (activeDownload, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	download, ok := a.active[key]
	if !ok || download.userID != userID || download.chatID != chatID {
		return activeDownload{}, false
	}
	return download, true
}
