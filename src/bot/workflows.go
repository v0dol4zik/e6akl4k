package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
	"musicbot/src/internal/telegram"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func (a *app) handleIncomingURL(message *tgbotapi.Message, rawURL, lang string) {
	a.openURL(message, rawURL, lang, "", "")
}

// openURL previews a link and offers the format keyboard, or starts a single track right away
// with the given format (the error report buttons) or the user's default format.
func (a *app) openURL(message *tgbotapi.Message, rawURL, lang, format, quality string) {
	operation := a.currentTiming(message.From.ID).begin("single", "link")
	status := a.sendText(message.Chat.ID, locale.Text("analyzing", lang), "HTML", nil)
	ctx, cancel := context.WithTimeout(a.ctx, 45*time.Second)
	ctx = withMediaOperation(ctx, operation)
	defer cancel()
	cacheFormat, cacheQuality := format, quality
	if !validDownloadOption(cacheFormat, cacheQuality) {
		cacheFormat, cacheQuality, _ = a.getPreference(message.From.ID)
	}
	preview, cacheHit := a.cachedYouTubePreview(ctx, rawURL, cacheFormat, cacheQuality)
	if !cacheHit {
		preview, cacheHit = a.directYouTubePreview(rawURL, cacheFormat, cacheQuality)
	}
	var err error
	if !cacheHit {
		queuedAt := time.Now()
		_, release, queueErr := a.lookups.Acquire(ctx)
		logMediaStageContext(ctx, "lookup_queue", sourceHost(rawURL), queuedAt, 0, queueErr == nil)
		if queueErr != nil {
			if errors.Is(queueErr, queue.ErrFull) && a.store != nil {
				a.store.increment(a.ctx, "queue_rejected")
			}
			a.finishLookupStop(ctx, message.Chat.ID, status, lang, queueErr)
			return
		}
		if requiresMusicResolution(rawURL) {
			rawURL = expandMusicShortLink(ctx, rawURL)
			if kind := musicCollectionKind(rawURL); kind != "" {
				result, handled, collectionErr := musicServiceTracklist(ctx, rawURL, true)
				release()
				if !a.finishLookupStop(ctx, message.Chat.ID, status, lang, collectionErr) {
					a.presentMusicCollection(operation, message, rawURL, kind, result, handled, collectionErr, status, lang)
				}
				return
			}
		}
		if quick, ok := a.fastYouTubePreview(ctx, rawURL); ok {
			preview = quick
		} else {
			preview, err = a.inspectURL(ctx, rawURL)
		}
		release()
	}
	if a.finishLookupStop(ctx, message.Chat.ID, status, lang, err) {
		return
	}
	if err != nil {
		a.reportError(errorReport{Stage: "preview", ChatID: message.Chat.ID, UserID: message.From.ID, URL: rawURL, Error: err.Error()})
		a.replaceStatusText(message.Chat.ID, status, previewErrorText(rawURL, err, lang))
		return
	}
	if requiresMusicResolution(rawURL) {
		a.presentSearchResults(operation, message.Chat.ID, message.From.ID, musicSearchQuery(preview), lang, status, true, preview.DurationSeconds)
		return
	}
	if preview.IsPlaylist {
		operation.mode = "playlist"
	}
	key, err := a.storeURL(pendingURL{URL: rawURL, ChatID: message.Chat.ID, UserID: message.From.ID, Preview: preview, operation: operation})
	if err != nil {
		log.Printf("save pending URL: %v", err)
		a.replaceStatusText(message.Chat.ID, status, locale.Text("internal_id_error", lang))
		return
	}
	if !preview.IsPlaylist {
		ready := validDownloadOption(format, quality)
		if !ready {
			format, quality, ready = a.getPreference(message.From.ID)
		}
		if ready {
			a.deleteStatusMessage(status)
			a.startDownload(message.From.ID, message.Chat.ID, key, format, quality, lang, nil)
			return
		}
	}
	text := previewText(preview, lang)
	var keyboard *tgbotapi.InlineKeyboardMarkup
	if preview.IsPlaylist {
		keyboard = rangeKeyboard(key, preview.TrackCount, a.cfg.MaxPlaylistTracks, lang)
	} else {
		keyboard = formatKeyboard(key, lang)
	}
	a.showChoiceKeyboard(message.Chat.ID, status, text, keyboard, key)
}

// previewErrorText explains a failed link preview; a geo-blocked service and a link that led to
// the service home page get their own hints instead of the raw error.
func previewErrorText(rawURL string, err error, lang string) string {
	switch {
	case errors.Is(err, errMusicServiceBlocked):
		return locale.Text("music_service_blocked", lang, "service", musicServiceName(rawURL, lang))
	case errors.Is(err, errGenericLinkPage):
		return locale.Text("link_generic_page", lang, "service", musicServiceName(rawURL, lang))
	}
	return locale.Text("preview_error", lang, "error", html.EscapeString(localizedMediaError(err.Error(), lang)))
}

// presentMusicCollection answers a playlist, album or artist link of a metadata-only service.
// A readable tracklist (Deezer, Yandex Music) is offered in ranges, and every selected track is
// then searched on YouTube and downloaded; a collection without one gets a hint.
func (a *app) presentMusicCollection(operation *mediaOperation, message *tgbotapi.Message, rawURL, kind string, result exportResult, handled bool, err error, status *tgbotapi.Message, lang string) {
	chatID, userID := message.Chat.ID, message.From.ID
	service := musicServiceName(rawURL, lang)
	notice := locale.Text("music_collection", lang, "kind", locale.Text("collection_kind_"+kind, lang), "service", service)
	switch {
	case errors.Is(err, errMusicServiceBlocked):
		a.reportError(errorReport{Stage: "preview", ChatID: chatID, UserID: userID, URL: rawURL, Error: err.Error()})
		a.replaceStatusText(chatID, status, locale.Text("music_service_blocked", lang, "service", service))
		return
	case err != nil && !errors.Is(err, errExportUnsupported) && !errors.Is(err, errExportEmpty):
		a.reportError(errorReport{Stage: "preview", ChatID: chatID, UserID: userID, URL: rawURL, Error: err.Error()})
		a.replaceStatusText(chatID, status, notice+"\n"+locale.Text("music_collection_read_error", lang, "error", html.EscapeString(err.Error()))+"\n"+locale.Text("music_collection_hint", lang))
		return
	case err != nil || !handled || len(result.lines()) == 0:
		// Spotify, Apple Music and Tidal collections and artist pages have no readable tracklist.
		a.replaceStatusText(chatID, status, notice+"\n"+locale.Text("music_collection_hint", lang))
		return
	}
	// Only the tracks read from the service can be searched, so a capped list counts those.
	preview := mediaPreview{URL: rawURL, Title: result.Name, TrackCount: len(result.Tracks), IsPlaylist: true, Tracks: result.Tracks, Extractor: tracklistExtractor}
	operation.mode = "playlist"
	key, keyErr := a.storeURL(pendingURL{URL: rawURL, ChatID: chatID, UserID: userID, Preview: preview, operation: operation})
	if keyErr != nil {
		log.Printf("save pending URL: %v", keyErr)
		a.replaceStatusText(chatID, status, notice+"\n"+locale.Text("music_collection_hint", lang))
		return
	}
	lines := []string{"📀 <b>" + html.EscapeString(shortenRunes(firstNonEmpty(result.Name, locale.Text("export_untitled", lang)), maxTitleLength)) + "</b>"}
	search := locale.Text("music_collection_search", lang, "kind", locale.Text("collection_kind_"+kind, lang), "service", service)
	lines = append(lines, locale.Text("preview_tracks", lang, "count", strconv.Itoa(preview.TrackCount)), "", search, locale.Text("choose_range", lang))
	markup := rangeKeyboard(key, preview.TrackCount, a.cfg.MaxPlaylistTracks, lang)
	text := strings.Join(lines, "\n")
	a.showChoiceKeyboard(chatID, status, text, markup, key)
}

// A stopped app leaves the update pending for recovery. A stopped lookup alone
// finishes its progress message, even if the extractor flattened the context error.
func (a *app) finishLookupStop(ctx context.Context, chatID int64, status *tgbotapi.Message, lang string, err error) bool {
	if err == nil {
		return false
	}
	if a.ctx.Err() != nil {
		return true
	}
	if cause := ctx.Err(); cause != nil {
		err = cause
	}
	var key string
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		key = "export_timeout"
	case errors.Is(err, context.Canceled):
		key = "cancelled"
	case errors.Is(err, queue.ErrFull):
		key = "queue_full"
	default:
		return false
	}
	a.replaceStatusText(chatID, status, locale.Text(key, lang))
	return true
}

func (a *app) handlePrivateSearch(message *tgbotapi.Message, query, lang string) {
	query = strings.TrimSpace(query)
	if len([]rune(query)) < inlineMinQueryLen {
		a.sendText(message.Chat.ID, locale.Text("search_too_short", lang), "", nil)
		return
	}
	operation := a.currentTiming(message.From.ID).begin("single", "text")
	if !a.offerHistoryResults(message, query, lang, operation) {
		a.presentSearchResults(operation, message.Chat.ID, message.From.ID, query, lang, nil, false, 0)
	}
}

func (a *app) presentSearchResults(operation *mediaOperation, chatID, userID int64, query, lang string, status *tgbotapi.Message, resolved bool, expectedDuration int) {
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()
	ctx = withMediaOperation(ctx, operation)
	// Only a plain text search needs a new progress message. The cache peek
	// is a UI hint, not a second source of results: runRankedLookup still owns
	// expiry, shared work, ranking and timing. Join the send before editing it.
	var progress chan *tgbotapi.Message
	if operation.entry == "text" && status == nil {
		if _, warm := a.searches.get(searchKey(query)); !warm {
			progress = make(chan *tgbotapi.Message, 1)
			go func() {
				progress <- a.sendTextContext(ctx, chatID, locale.Text("searching", lang), "HTML", nil)
			}()
		}
	}
	candidates, err := a.runRankedLookup(ctx, query, expectedDuration)
	if progress != nil {
		status = <-progress
	}
	if a.finishLookupStop(ctx, chatID, status, lang, err) {
		return
	}
	if errors.Is(err, errNothingFound) {
		// A query with no results is an answer, not a failure to report.
		a.replaceStatusText(chatID, status, locale.Text("nothing_found", lang))
		return
	}
	if err != nil {
		a.reportError(errorReport{Stage: "search", ChatID: chatID, UserID: userID, Query: query, Error: err.Error()})
		a.replaceStatusText(chatID, status, locale.Text("search_error", lang))
		return
	}
	a.showSearchCandidates(ctx, operation, chatID, userID, lang, status, resolved, candidates, "")
}

func (a *app) showSearchCandidates(ctx context.Context, operation *mediaOperation, chatID, userID int64, lang string, status *tgbotapi.Message, resolved bool, candidates []inlineCandidate, moreQuery string) {
	if a.store != nil {
		a.store.increment(a.ctx, "searches")
	}
	keys := make([]string, 0, len(candidates))
	visible := make([]inlineCandidate, 0, len(candidates))
	for _, item := range candidates {
		seconds := inlineDurationSeconds(item.Duration)
		sourceID, extractor := item.SourceID, item.Extractor
		if sourceID == "" || extractor == "" {
			parts := strings.Split(item.CacheKey, ":")
			if len(parts) >= 2 {
				extractor, sourceID = parts[0], parts[1]
			}
		}
		preview := mediaPreview{URL: item.URL, Title: item.Title, Artist: item.Artist, Duration: item.Duration, DurationSeconds: seconds, TrackCount: 1, SourceID: sourceID, Extractor: extractor}
		pending := pendingURL{URL: item.URL, ChatID: chatID, UserID: userID, Preview: preview, operation: operation}
		if len(keys) == 0 {
			pending.moreQuery = moreQuery
		}
		key, keyErr := a.storeURL(pending)
		if keyErr == nil {
			visible = append(visible, item)
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		a.replaceStatusText(chatID, status, locale.Text("nothing_found", lang))
		return
	}
	prefix := searchResultsHeader(resolved, lang)
	keyboard := searchKeyboard(keys, visible, lang)
	if moreQuery != "" {
		prefix = locale.Text("search_history", lang)
		keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("search_more", lang), "ytmore:"+keys[0])))
	}
	shown := a.showChoiceKeyboard(chatID, status, prefix, keyboard, keys...)
	logMediaStageContext(ctx, "search_results", "telegram", operation.started, 0, shown)
}

func (a *app) showChoiceKeyboard(chatID int64, status *tgbotapi.Message, text string, keyboard *tgbotapi.InlineKeyboardMarkup, keys ...string) bool {
	if status != nil {
		edit := tgbotapi.NewEditMessageTextAndMarkup(status.Chat.ID, status.MessageID, text, *keyboard)
		edit.ParseMode = "HTML"
		if _, err := telegram.Send(a.bot, edit); err == nil {
			a.waitForChoice(keys...)
			return true
		}
	}
	if a.sendText(chatID, text, "HTML", keyboard) == nil {
		return false
	}
	a.waitForChoice(keys...)
	return true
}

// searchResultsHeader picks the results caption for a fresh search or a resolved metadata link.
func searchResultsHeader(resolved bool, lang string) string {
	if resolved {
		return locale.Text("resolved_results", lang)
	}
	return locale.Text("search_results", lang)
}

func (a *app) handleSearchPick(callback *tgbotapi.CallbackQuery) {
	key := strings.TrimPrefix(callback.Data, "pick:")
	chatID := callback.From.ID
	if callback.Message != nil && callback.Message.Chat != nil {
		chatID = callback.Message.Chat.ID
	}
	lang := a.langOrDefault(callback.From.ID)
	pending, ok := a.selectURL(key, callback.From.ID, chatID)
	if !ok {
		a.sendText(callback.From.ID, locale.Text("action_unavailable", lang), "", nil)
		return
	}
	if format, quality, ok := a.getPreference(callback.From.ID); ok {
		a.startDownload(callback.From.ID, chatID, key, format, quality, lang, callback)
		return
	}
	if a.safeEdit(callback, previewText(pending.Preview, lang), "HTML", formatKeyboard(key, lang)) != nil {
		a.waitForChoice(key)
	}
}

func (a *app) handleRangeChoice(callback *tgbotapi.CallbackQuery) {
	parts := strings.SplitN(callback.Data, ":", 3)
	if len(parts) != 3 || callback.Message == nil || callback.Message.Chat == nil {
		return
	}
	chatID := callback.Message.Chat.ID
	lang := a.langOrDefault(callback.From.ID)
	pending, ok := a.getURL(parts[2], callback.From.ID, chatID)
	if !ok {
		a.sendText(callback.From.ID, locale.Text("action_unavailable", lang), "", nil)
		return
	}
	if !pending.Preview.IsPlaylist || len(pending.Batch) > 0 || pending.RangeStart != 0 {
		return
	}
	if number, nav := strings.CutPrefix(parts[1], "page"); nav {
		page, err := strconv.Atoi(number)
		if err != nil || strconv.Itoa(page) != number {
			return
		}
		markup := rangePageKeyboard(parts[2], pending.Preview.TrackCount, a.cfg.MaxPlaylistTracks, page, lang, pending.URL != "")
		if markup != nil {
			// Paging is stateless. If Telegram rejects the edit, keep the
			// original buttons usable without sending a second preview.
			edit := tgbotapi.NewEditMessageReplyMarkup(chatID, callback.Message.MessageID, *markup)
			_, _ = telegram.Send(a.bot, edit)
		}
		return
	}
	start, end, ok := playlistRange(parts[1], pending.Preview.TrackCount, a.cfg.MaxPlaylistTracks)
	if !ok {
		return
	}
	if _, ok = a.selectURL(parts[2], callback.From.ID, chatID); !ok {
		return
	}
	pending, ok = a.setURLRange(parts[2], callback.From.ID, chatID, start, end)
	if !ok {
		return
	}
	if format, quality, ok := a.getPreference(callback.From.ID); ok {
		a.startDownload(callback.From.ID, chatID, parts[2], format, quality, lang, callback)
		return
	}
	text := previewText(pending.Preview, lang) + "\n" + locale.Text("selected_range", lang, "start", strconv.Itoa(start), "end", strconv.Itoa(end))
	if a.safeEdit(callback, text, "HTML", formatKeyboard(parts[2], lang)) != nil {
		a.waitForChoice(parts[2])
	}
}

// playlistRange resolves a range button of a playlist with count tracks into its first and last
// track; a range may lie anywhere in the playlist but select at most limit tracks.
func playlistRange(choice string, count, limit int) (int, int, bool) {
	if count < 1 || limit < 1 {
		return 0, 0, false
	}
	switch choice {
	case "10":
		return 1, min(10, limit, count), true
	case "25":
		return 1, min(25, limit, count), true
	case "limit", "75", "all":
		return 1, min(limit, count), true
	}
	bounds := strings.SplitN(choice, "-", 2)
	if len(bounds) != 2 {
		return 0, 0, false
	}
	start, startErr := strconv.Atoi(bounds[0])
	end, endErr := strconv.Atoi(bounds[1])
	if startErr != nil || endErr != nil || strconv.Itoa(start) != bounds[0] || strconv.Itoa(end) != bounds[1] {
		return 0, 0, false
	}
	if start < 1 || end < start || end > count || end-start+1 > limit {
		return 0, 0, false
	}
	return start, end, true
}

// musicSearchQuery is the YouTube query for a music-service track: "Artist Title", or the title
// alone when the service names no artist.
func musicSearchQuery(preview mediaPreview) string {
	return strings.TrimSpace(preview.Artist + " " + preview.Title)
}

func requiresMusicResolution(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	for _, domain := range []string{"spotify.com", "music.apple.com", "deezer.com", "tidal.com"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func previewText(preview mediaPreview, lang string) string {
	title := html.EscapeString(shortenRunes(firstNonEmpty(preview.Title, "Unknown"), maxTitleLength))
	artist := html.EscapeString(shortenRunes(preview.Artist, maxTitleLength))
	lines := []string{"<b>" + title + "</b>"}
	if artist != "" {
		lines = append(lines, artist)
	}
	if preview.Duration != "" {
		lines = append(lines, html.EscapeString(preview.Duration))
	}
	if preview.IsPlaylist {
		lines = append(lines, locale.Text("preview_tracks", lang, "count", strconv.Itoa(preview.TrackCount)))
	}
	if preview.Estimated128 > 0 {
		lines = append(lines, locale.Text("preview_sizes", lang, "size128", humanSize(preview.Estimated128, lang), "size320", humanSize(preview.Estimated320, lang)))
	}
	if preview.IsPlaylist {
		lines = append(lines, locale.Text("choose_range", lang))
	} else {
		lines = append(lines, locale.Text("choose_format", lang))
	}
	return strings.Join(lines, "\n")
}

func sourceCacheKey(extractor, id, format, quality string) string {
	if id == "" {
		return ""
	}
	extractor = strings.ToLower(extractor)
	if extractor == "newgrounds:audio" {
		extractor = "newgrounds"
	}
	if strings.Contains(extractor, "youtube") || extractor == "" {
		extractor = "youtube"
	}
	return extractor + ":" + id + ":" + strings.ToLower(format) + ":" + strings.ToLower(quality)
}

func generalCacheKey(rawURL, format, quality string) string {
	parsed, err := url.Parse(rawURL)
	if err == nil {
		parsed.Fragment = ""
		parsed.Host = strings.ToLower(parsed.Host)
		rawURL = parsed.String()
	}
	sum := sha256.Sum256([]byte(rawURL))
	return "url:" + hex.EncodeToString(sum[:16]) + ":" + strings.ToLower(format) + ":" + strings.ToLower(quality)
}

var (
	errCachePrepare  = errors.New("cache preparation failed")
	errCacheDelivery = errors.New("cached track delivery not confirmed")
)

// tryCachedDownload delivers a single track through the file_id cache channel. handled is false when
// the caller must download it the usual way; tooLarge means the track does not fit the Telegram
// limit in this format and lighter formats were offered instead. Only a confirmed user send
// returns an entry. Keep diagnostics here; the caller owns terminal feedback.
func (a *app) tryCachedDownload(ctx context.Context, chatID int64, pending pendingURL, format, quality, lang string, queued func(int), reporters ...*statusReporter) (handled bool, delivered *cachedAudio, tooLarge bool, err error) {
	if a.store == nil {
		return false, nil, false, nil
	}
	urlKey := downloadIdentity(pending.URL, format, quality)
	keys := []string{}
	if source := sourceCacheKey(pending.Preview.Extractor, pending.Preview.SourceID, format, quality); source != "" {
		keys = append(keys, source)
	}
	keys = append(keys, urlKey)
	// The same track found through a different URL or service: exact keys stay first,
	// fingerprint candidates only extend the lookup after they miss.
	fingerprintKeys := map[string]bool{}
	seen := map[string]bool{}
	for _, key := range keys {
		seen[key] = true
	}
	for _, candidate := range a.store.audioFingerprintKeys(ctx, pending.Preview.Artist, pending.Preview.Title, format, quality) {
		if candidate.CacheKey == "" || seen[candidate.CacheKey] {
			continue
		}
		seen[candidate.CacheKey] = true
		keys = append(keys, candidate.CacheKey)
		fingerprintKeys[candidate.CacheKey] = true
	}
	for _, key := range keys {
		if entry, ok := a.store.cachedAudio(ctx, key, a.cfg.CacheTTL); ok {
			if fingerprintKeys[key] && !fingerprintMatches(entry, pending.Preview, format, quality) {
				// A different encoding or cut is not a cache hit.
				continue
			}
			started := time.Now()
			confirmed, err := a.sendCachedAudio(ctx, chatID, entry, lang)
			logMediaStageContext(ctx, "telegram_file_id_send", "telegram", started, 0, err == nil, "media_size_bytes", entry.Size, "cache_hit", true, "format", entry.Format)
			if err == nil {
				a.confirmMedia(receiptFrom(ctx), confirmed, true, 1)
				mediaOperationFromContext(ctx).delivered(ctx)
				a.store.increment(a.ctx, "cache_hits")
				if fingerprintKeys[key] {
					a.store.increment(ctx, "fingerprint_cache_hits")
				}
				return true, &entry, false, nil
			} else if ctx.Err() != nil {
				return true, nil, false, ctx.Err()
			} else if !invalidCachedFileError(err) {
				a.reportError(errorReport{Stage: "cache_send", ChatID: chatID, UserID: pending.UserID, URL: pending.URL, Format: format + " " + quality, Error: err.Error()})
				return true, nil, false, errCacheDelivery
			}
			a.store.deleteCachedAudio(ctx, key)
		}
	}
	if a.cfg.CacheChatID == 0 {
		return false, nil, false, nil
	}
	entry, err := a.ensureCachedAudio(ctx, pending, format, quality, queued, reporters...)
	if err != nil {
		if ctx.Err() != nil {
			return true, nil, false, ctx.Err()
		}
		if errors.Is(err, queue.ErrFull) || errors.Is(err, context.Canceled) || errors.Is(err, errDiskFull) {
			return true, nil, false, err
		}
		var oversized fileTooLargeError
		if errors.As(err, &oversized) {
			a.offerLighterFormats(chatID, pending.UserID, []downloadResult{oversized.Result}, format, quality, pending.Delivery, lang, &pending)
			return true, nil, true, nil
		}
		a.checkDownloadCookieFailure(err.Error(), sourceHost(pending.URL))
		a.reportError(errorReport{Stage: "download", ChatID: chatID, UserID: pending.UserID, URL: pending.URL, Format: format + " " + quality, Error: err.Error()})
		if code := vkVideoErrorCode(err.Error()); code != "" {
			return true, nil, false, code
		}
		return true, nil, false, errCachePrepare
	}
	started := time.Now()
	confirmed, err := a.sendCachedAudio(ctx, chatID, entry, lang)
	logMediaStageContext(ctx, "telegram_file_id_send", "telegram", started, 0, err == nil, "media_size_bytes", entry.Size, "cache_hit", !entry.staged, "format", entry.Format)
	if err != nil {
		if ctx.Err() != nil {
			return true, nil, false, ctx.Err()
		}
		if invalidCachedFileError(err) {
			a.store.deleteCachedAudio(ctx, entry.Key)
			return false, nil, false, nil
		}
		a.reportError(errorReport{Stage: "cache_send", ChatID: chatID, UserID: pending.UserID, URL: pending.URL, Format: format + " " + quality, Error: err.Error()})
		return true, nil, false, errCacheDelivery
	}
	a.confirmMedia(receiptFrom(ctx), confirmed, !entry.staged, 1)
	mediaOperationFromContext(ctx).delivered(ctx)
	return true, &entry, false, nil
}

func (a *app) ensureCachedAudio(ctx context.Context, pending pendingURL, format, quality string, queued func(int), reporters ...*statusReporter) (cachedAudio, error) {
	var reporter *statusReporter
	if len(reporters) > 0 {
		reporter = reporters[0]
	}
	ctx = withStatusReporter(ctx, reporter)
	if a.store == nil {
		return cachedAudio{}, errors.New("SQLite-кэш недоступен")
	}
	if a.cfg.CacheChatID == 0 {
		return cachedAudio{}, errors.New("cache-канал не настроен")
	}
	urlKey := downloadIdentity(pending.URL, format, quality)
	return a.flights.doContext(ctx, urlKey, func(ctx context.Context) (cachedAudio, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stopShutdown := context.AfterFunc(a.ctx, cancel)
		defer stopShutdown()
		if cached, ok := a.store.cachedAudio(ctx, urlKey, a.cfg.CacheTTL); ok {
			return cached, nil
		}
		results, downloadErr := a.runDownloadRangeQueuedWithPreview(ctx, pending.URL, format, quality, pending.RangeStart, pending.RangeEnd, pending.Preview, queued, nil)
		if downloadErr != nil {
			return cachedAudio{}, downloadErr
		}
		defer a.downloader.clearSessions(results)
		if len(results) == 1 && results[0].TooLarge {
			return cachedAudio{}, fileTooLargeError{Result: results[0], Limit: a.fileLimit()}
		}
		if len(results) != 1 || results[0].Error != "" || !regularFileExists(results[0].FilePath) {
			reason := "загрузка не вернула один готовый трек"
			if len(results) > 0 && results[0].Error != "" {
				reason = results[0].Error
			}
			return cachedAudio{}, errors.New(reason)
		}
		result := results[0]
		info, statErr := os.Stat(result.FilePath)
		if statErr != nil {
			return cachedAudio{}, statErr
		}
		if info.Size() > a.fileLimit() {
			result.TooLarge, result.Size = true, info.Size()
			return cachedAudio{}, fileTooLargeError{Result: result, Limit: a.fileLimit()}
		}
		entry := cachedAudio{staged: true, Key: urlKey, Title: result.Title, Artist: result.Artist, Duration: result.Duration, Format: format, Quality: quality, Size: info.Size(), Source: sourceHost(result.URL)}
		if telegramAudioFormat(format) {
			progress := newUploadBatchProgress(ctx, reporter, info.Size())
			audio := tgbotapi.NewAudio(a.cfg.CacheChatID, uploadFileForResult(result, progress))
			audio.Title, audio.Performer = displayTrackTitle(result.Artist, result.Title), result.Artist
			uploadStarted := time.Now()
			sent, sendErr := telegram.SendContext(progress.ctx, a.bot, audio)
			progress.cancel()
			logMediaStageContext(ctx, "telegram_upload", "telegram", uploadStarted, info.Size(), sendErr == nil && sent.Audio != nil, "mode", "multipart", "format", format)
			if sendErr != nil || sent.Audio == nil {
				return cachedAudio{}, firstError(sendErr, errors.New("Telegram не вернул audio file_id"))
			}
			entry.FileID, entry.MediaType = sent.Audio.FileID, "audio"
		} else {
			progress := newUploadBatchProgress(ctx, reporter, info.Size())
			document := tgbotapi.NewDocument(a.cfg.CacheChatID, uploadFileForResult(result, progress))
			uploadStarted := time.Now()
			sent, sendErr := telegram.SendContext(progress.ctx, a.bot, document)
			progress.cancel()
			logMediaStageContext(ctx, "telegram_upload", "telegram", uploadStarted, info.Size(), sendErr == nil && sent.Document != nil, "mode", "multipart", "format", format)
			if sendErr != nil || sent.Document == nil {
				return cachedAudio{}, firstError(sendErr, errors.New("Telegram не вернул document file_id"))
			}
			entry.FileID, entry.MediaType = sent.Document.FileID, "document"
		}
		if putErr := a.storeCachedAudioAliases(ctx, entry, result.CacheKey); putErr != nil {
			return cachedAudio{}, putErr
		}
		return entry, nil
	})
}

func (a *app) storeCachedAudioAliases(ctx context.Context, entry cachedAudio, aliasKey string) error {
	if err := a.store.putCachedAudio(ctx, entry); err != nil {
		return err
	}
	if aliasKey != "" && aliasKey != entry.Key {
		alias := entry
		alias.Key = aliasKey
		_ = a.store.putCachedAudio(ctx, alias)
	}
	return nil
}

func sourceHost(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" {
		return "unknown"
	}
	return strings.ToLower(parsed.Hostname())
}

func (a *app) sendCachedAudio(ctx context.Context, chatID int64, entry cachedAudio, lang string, details ...downloadResult) (bool, error) {
	result := downloadResult{Title: entry.Title, Artist: entry.Artist, Duration: entry.Duration, Source: entry.Source, Quality: entry.Quality}
	if len(details) > 0 {
		result = details[0]
		if result.Source == "" {
			result.Source = entry.Source
		}
		if result.Quality == "" {
			result.Quality = entry.Quality
		}
	}
	if entry.MediaType == "document" || !telegramAudioFormat(entry.Format) {
		document := tgbotapi.NewDocument(chatID, tgbotapi.FileID(entry.FileID))
		document.Caption = buildCaption(result, entry.Size, entry.Format, lang, 1, 1)
		document.ParseMode = "HTML"
		message, err := telegram.SendContext(ctx, a.bot, document)
		return confirmedDocument(message), err
	}
	audio := tgbotapi.NewAudio(chatID, tgbotapi.FileID(entry.FileID))
	audio.Title, audio.Performer = displayTrackTitle(entry.Artist, entry.Title), entry.Artist
	audio.Caption = buildCaption(result, entry.Size, entry.Format, lang, 1, 1)
	audio.ParseMode = "HTML"
	message, err := telegram.SendContext(ctx, a.bot, audio)
	return confirmedAudio(message), err
}

func invalidCachedFileError(err error) bool {
	apiErr, ok := telegram.APIError(err)
	if !ok || apiErr.Code != http.StatusBadRequest {
		return false
	}
	message := strings.ToLower(apiErr.Message)
	return strings.Contains(message, "wrong file identifier") || strings.Contains(message, "file_id") || strings.Contains(message, "file reference")
}

func firstError(primary, fallback error) error {
	if primary != nil {
		return primary
	}
	return fallback
}

func (a *app) editStatusMessage(message *tgbotapi.Message, text string) {
	if message == nil {
		return
	}
	edit := tgbotapi.NewEditMessageText(message.Chat.ID, message.MessageID, text)
	edit.ParseMode = "HTML"
	_, _ = telegram.Send(a.bot, edit)
}

func (a *app) editStatusMessageFinal(message *tgbotapi.Message, text string) {
	if message == nil {
		return
	}
	empty := tgbotapi.NewInlineKeyboardMarkup()
	edit := tgbotapi.NewEditMessageTextAndMarkup(message.Chat.ID, message.MessageID, text, empty)
	edit.ParseMode = "HTML"
	_, _ = telegram.Send(a.bot, edit)
}

func (a *app) deleteStatusMessage(message *tgbotapi.Message) {
	if message == nil || message.Chat == nil {
		return
	}
	if _, err := telegram.Request(a.bot, tgbotapi.NewDeleteMessage(message.Chat.ID, message.MessageID)); err != nil {
		log.Printf("Не удалось удалить завершённый статус загрузки: %v", err)
	}
}

// handleQueueError tells the user why a queued job failed; real failures (not a full queue or a
// cancellation) are also forwarded to the operator chat with the given report context.
func (a *app) handleQueueError(chatID int64, lang string, err error, report errorReport) {
	if errors.Is(err, queue.ErrFull) {
		a.sendText(chatID, locale.Text("queue_full", lang), "", nil)
		return
	}
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		report.ChatID, report.Error = chatID, err.Error()
		a.reportError(report)
		a.sendText(chatID, locale.Text("download_error", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
	}
}

func (a *app) handleAdminStats(message *tgbotapi.Message) {
	if !a.requireAdmin(message, false) || a.store == nil {
		return
	}
	lang := a.langOrDefault(message.From.ID)
	stats, err := a.store.stats(a.ctx)
	if err != nil {
		a.sendText(message.Chat.ID, locale.Text("admin_stats_error", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
		return
	}
	text := locale.Text("admin_stats", lang,
		"users", strconv.FormatInt(stats.UniqueUsers, 10),
		"cached", strconv.FormatInt(stats.CachedTracks, 10),
		"ok", strconv.FormatInt(stats.DownloadsOK, 10),
		"partial", strconv.FormatInt(stats.DownloadsPartial, 10),
		"failed", strconv.FormatInt(stats.DownloadsFailed, 10),
		"cancelled", strconv.FormatInt(stats.Cancelled, 10),
		"too_large", strconv.FormatInt(stats.TooLarge, 10),
		"cookies", strconv.FormatInt(stats.CookieErrors, 10),
		"hits", strconv.FormatInt(stats.CachedDeliveries, 10),
		"total", strconv.FormatInt(stats.DeliveredTracks, 10),
		"searches", strconv.FormatInt(stats.Searches, 10),
		"limited", strconv.FormatInt(stats.RateLimited, 10),
		"rejected", strconv.FormatInt(stats.QueueRejected, 10))
	a.sendText(message.Chat.ID, text, "HTML", nil)
}

func (a *app) handleAdminStatus(message *tgbotapi.Message) {
	if !a.requireAdmin(message, false) {
		return
	}
	lang := a.langOrDefault(message.From.ID)
	da, dw, dc := a.downloads.Snapshot()
	la, lw, lc := a.lookups.Snapshot()
	aa, aw, ac := a.archives.Snapshot()
	text := locale.Text("admin_status", lang,
		"downloads_active", strconv.Itoa(da),
		"downloads_capacity", strconv.Itoa(dc),
		"downloads_waiting", strconv.Itoa(dw),
		"lookups_active", strconv.Itoa(la),
		"lookups_capacity", strconv.Itoa(lc),
		"lookups_waiting", strconv.Itoa(lw),
		"archives_active", strconv.Itoa(aa),
		"archives_capacity", strconv.Itoa(ac),
		"archives_waiting", strconv.Itoa(aw),
		"active_users", strconv.Itoa(a.activeUserCount()))
	a.sendText(message.Chat.ID, text, "HTML", nil)
}

func (a *app) activeUserCount() int { a.mu.Lock(); defer a.mu.Unlock(); return len(a.activeUser) }

// handleIncomingBatch previews every link of a multi-link message and offers one format for all of them.
// Playlists are rejected as a whole; links that fail to preview are listed and skipped.
func (a *app) handleIncomingBatch(message *tgbotapi.Message, urls []string, lang string) {
	operation := a.currentTiming(message.From.ID).begin("batch", "links")
	chatID, userID := message.Chat.ID, message.From.ID
	if len(urls) > maxBatchLinks {
		a.sendText(chatID, locale.Text("batch_limit", lang, "max", strconv.Itoa(maxBatchLinks)), "HTML", nil)
		urls = urls[:maxBatchLinks]
	}
	status := a.sendText(chatID, locale.Text("analyzing", lang), "HTML", nil)
	ctx, cancel := context.WithTimeout(a.ctx, 45*time.Second)
	ctx = withMediaOperation(ctx, operation)
	defer cancel()
	cacheFormat, cacheQuality, _ := a.getPreference(userID)
	inspected := a.inspectBatchLinks(ctx, urls, cacheFormat, cacheQuality)
	kept := make([]string, 0, len(urls))
	previews := make([]mediaPreview, 0, len(urls))
	var failed []string
	for index, rawURL := range urls {
		if requiresMusicResolution(rawURL) {
			failed = append(failed, locale.Text("batch_link_failed", lang, "url", html.EscapeString(rawURL), "error", locale.Text("batch_search_only", lang)))
			continue
		}
		preview, previewErr := inspected[index].preview, inspected[index].err
		if previewErr != nil {
			a.reportError(errorReport{Stage: "batch_preview", ChatID: chatID, UserID: userID, URL: rawURL, Error: previewErr.Error()})
			failed = append(failed, locale.Text("batch_link_failed", lang, "url", html.EscapeString(rawURL), "error", html.EscapeString(localizedMediaError(previewErr.Error(), lang))))
			continue
		}
		if preview.IsPlaylist {
			a.sendText(chatID, locale.Text("batch_no_playlists", lang), "HTML", nil)
			return
		}
		kept = append(kept, rawURL)
		previews = append(previews, preview)
	}
	if len(kept) == 0 {
		a.sendText(chatID, strings.Join(append([]string{locale.Text("nothing_found", lang)}, failed...), "\n"), "HTML", nil)
		return
	}
	batchPreview := mediaPreview{
		URL: kept[0], Title: locale.Text("batch_title", lang, "count", strconv.Itoa(len(kept))),
		TrackCount: len(kept), Extractor: "batch",
	}
	for _, preview := range previews {
		batchPreview.DurationSeconds += preview.DurationSeconds
		batchPreview.Estimated128 += preview.Estimated128
		batchPreview.Estimated320 += preview.Estimated320
	}
	key, err := a.storeURL(pendingURL{URL: kept[0], ChatID: chatID, UserID: userID, Preview: batchPreview, Batch: kept, BatchPreviews: previews, operation: operation})
	if err != nil {
		log.Printf("save pending batch: %v", err)
		return
	}
	if format, quality, ok := a.getPreference(userID); ok {
		// The format keyboard is skipped, so the skipped-link report must be shown on its own:
		// the status message is reused for it instead of being deleted.
		if len(failed) > 0 {
			a.replaceStatusText(chatID, status, strings.Join(failed, "\n"))
		} else {
			a.deleteStatusMessage(status)
		}
		a.startDownload(userID, chatID, key, format, quality, lang, nil)
		return
	}
	text := batchPreviewText(previews, failed, lang)
	keyboard := formatKeyboard(key, lang)
	a.showChoiceKeyboard(chatID, status, text, keyboard, key)
}

// replaceStatusText rewrites a status message with text (HTML) and falls back to a new message.
func (a *app) replaceStatusText(chatID int64, status *tgbotapi.Message, text string) {
	if status != nil {
		edit := tgbotapi.NewEditMessageText(status.Chat.ID, status.MessageID, text)
		edit.ParseMode = "HTML"
		if _, err := telegram.Send(a.bot, edit); err == nil {
			return
		}
	}
	a.sendText(chatID, text, "HTML", nil)
}

func batchPreviewText(previews []mediaPreview, failed []string, lang string) string {
	lines := []string{locale.Text("batch_preview", lang, "count", strconv.Itoa(len(previews)))}
	for i, preview := range previews {
		lines = append(lines, strconv.Itoa(i+1)+". "+batchTrackLabel(preview))
	}
	lines = append(lines, failed...)
	lines = append(lines, locale.Text("choose_format", lang))
	return strings.Join(lines, "\n")
}

func batchTrackLabel(preview mediaPreview) string {
	label := html.EscapeString(shortenRunes(firstNonEmpty(displayTrackTitle(preview.Artist, preview.Title), preview.URL, "Unknown"), 80))
	if preview.Artist != "" {
		label = html.EscapeString(shortenRunes(preview.Artist, 60)) + " — " + label
	}
	if preview.Duration != "" {
		label += " · " + html.EscapeString(preview.Duration)
	}
	return label
}

// downloadBatch sends cache hits immediately and prepares at most two missing tracks
// concurrently. Fresh audio keeps the requested media-group or ZIP delivery.
func (a *app) downloadBatch(ctx context.Context, chatID int64, pending pendingURL, format, quality, lang string, status *tgbotapi.Message, reporter *statusReporter) (deliveryReport, error) {
	total := len(pending.Batch)
	report := deliveryReport{}
	if pending.Delivery != "zip" && a.cfg.BatchStreamResults {
		items := make([]pendingURL, len(pending.Batch))
		keys := make(map[string]bool)
		unique := true
		for i, rawURL := range pending.Batch {
			items[i] = pendingURL{URL: rawURL}
			if i < len(pending.BatchPreviews) {
				items[i].Preview = pending.BatchPreviews[i]
			}
			key := downloadIdentity(rawURL, format, quality)
			if keys[key] {
				unique = false
			}
			keys[key] = true
		}
		// Aliases retain their one shared session until album delivery finishes.
		if unique {
			report, err := a.streamBatch(ctx, chatID, items, format, quality, lang, reporter)
			if err == nil {
				a.sendPlaylistSummary(chatID, report, lang)
			}
			return report, err
		}
	}
	var uncached []pendingURL
	var positions []int
	for i, rawURL := range pending.Batch {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if receiptFrom(ctx).sent(i + 1) {
			report.Delivered++
			continue
		}
		preview := mediaPreview{URL: rawURL}
		if i < len(pending.BatchPreviews) {
			preview = pending.BatchPreviews[i]
		}
		reporter.stage(locale.Text("batch_progress", lang, "current", strconv.Itoa(i+1), "total", strconv.Itoa(total), "title", html.EscapeString(shortenRunes(firstNonEmpty(preview.Title, rawURL), 80))))
		item := pendingURL{URL: rawURL, ChatID: pending.ChatID, UserID: pending.UserID, Preview: preview, Delivery: pending.Delivery}
		if pending.Delivery != "zip" {
			if delivered, handled, err := a.sendBatchCached(ctx, chatID, i+1, item, format, quality, lang); handled {
				if err != nil {
					return report, err
				}
				if delivered {
					report.Delivered++
				} else {
					report.Failed++
				}
				continue
			}
		}
		positions = append(positions, i+1)
		uncached = append(uncached, item)
	}
	results, downloadErr := a.downloadConcurrent(ctx, uncached, format, quality, func(position int) { reporter.stage(locale.Text("queued", lang, "position", strconv.Itoa(position))) })
	defer a.downloader.clearSessions(results)
	for i := range min(len(results), len(positions)) {
		results[i].Position = positions[i]
	}
	if downloadErr != nil && len(results) == 0 {
		return report, downloadErr
	}
	for _, result := range results {
		if result.Error != "" && !result.TooLarge {
			a.checkDownloadCookieFailure(result.Error, sourceHost(result.URL))
		}
	}
	if len(results) > 0 {
		if pending.Delivery == "zip" {
			_, releaseArchive, queueErr := a.archives.AcquireNotify(ctx, func(position int) {
				a.editStatusMessage(status, locale.Text("archive_queued", lang, "position", strconv.Itoa(position)))
			})
			if queueErr != nil {
				return report, queueErr
			}
			delivered, err := a.sendZIPArchives(ctx, chatID, results, format, lang, nil, reporter)
			report.add(delivered)
			releaseArchive()
			return report, firstError(err, downloadErr)
		}
		reporter.stage(locale.Text("stage_prepare", lang))
		sent, err := a.sendResultsIndividuallyWithSummary(chatID, results, format, lang, false, reporter)
		report.add(sent)
		if err != nil {
			return report, err
		}
		if report.Interrupted {
			return report, ctx.Err()
		}
	}
	if downloadErr != nil {
		return report, downloadErr
	}
	summary := locale.Text("all_sent_summary", lang, "sent", strconv.Itoa(report.Delivered), "total", strconv.Itoa(report.Delivered+report.Failed))
	if report.Failed > 0 {
		summary = locale.Text("batch_partial", lang, "ok", strconv.Itoa(report.Delivered), "failed", strconv.Itoa(report.Failed))
	}
	a.sendText(chatID, summary, "HTML", nil)
	return report, nil
}

// hasCachedAudio reports whether a usable file_id cache entry exists for the item without sending it.
func (a *app) hasCachedAudio(ctx context.Context, item pendingURL, format, quality string) bool {
	if a.store == nil {
		return false
	}
	if source := sourceCacheKey(item.Preview.Extractor, item.Preview.SourceID, format, quality); source != "" {
		if _, ok := a.store.cachedAudio(ctx, source, a.cfg.CacheTTL); ok {
			return true
		}
	}
	_, ok := a.store.cachedAudio(ctx, generalCacheKey(item.URL, format, quality), a.cfg.CacheTTL)
	return ok
}

// sendBatchCached re-sends a batch link from the file_id cache. handled is false when there is no
// usable cache entry and the link must be downloaded.
func (a *app) sendBatchCached(ctx context.Context, chatID int64, position int, item pendingURL, format, quality, lang string) (delivered, handled bool, interrupted error) {
	if a.store == nil {
		return false, false, nil
	}
	keys := slices.Compact([]string{
		sourceCacheKey(item.Preview.Extractor, item.Preview.SourceID, format, quality),
		downloadIdentity(item.URL, format, quality),
		generalCacheKey(item.URL, format, quality),
	})
	for _, key := range keys {
		if key == "" {
			continue
		}
		entry, ok := a.store.cachedAudio(ctx, key, a.cfg.CacheTTL)
		if !ok {
			continue
		}
		started := time.Now()
		confirmed, err := a.sendCachedAudio(ctx, chatID, entry, lang)
		logMediaStageContext(ctx, "telegram_file_id_send", "telegram", started, 0, err == nil, "media_size_bytes", entry.Size, "cache_hit", true, "format", entry.Format)
		if err == nil {
			a.confirmMedia(receiptFrom(ctx), confirmed, true, position)
			mediaOperationFromContext(ctx).delivered(ctx)
			a.store.increment(a.ctx, "cache_hits")
			return true, true, nil
		}
		if ctx.Err() != nil {
			return false, true, ctx.Err()
		}
		if invalidCachedFileError(err) {
			a.store.deleteCachedAudio(ctx, key)
			continue
		}
		a.reportError(errorReport{Stage: "cache_send", ChatID: chatID, UserID: item.UserID, URL: item.URL, Format: format + " " + quality, Error: err.Error()})
		a.sendText(chatID, locale.Text("download_error", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
		return false, true, nil
	}
	return false, false, nil
}
