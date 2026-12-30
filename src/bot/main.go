package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
	"musicbot/src/internal/settings"
	"musicbot/src/internal/telegram"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const (
	maxFileSize int64 = settings.MaxFileSize
	// localMaxFileSize is the upload limit of a local Telegram Bot API server in --local mode.
	localMaxFileSize     int64 = settings.LocalMaxFileSize
	mediaGroupMaxBytes         = 10 * maxFileSize
	playlistZIPThreshold       = 10
	// maxPlaylistTracks is the default cap on the tracks of one request, and
	// maxPlaylistTracksCeiling the highest MAX_PLAYLIST_TRACKS; a longer playlist is reachable
	// through the range buttons, and any selection is downloaded in bounded batches.
	maxPlaylistTracks        = settings.MaxPlaylistTracks
	maxPlaylistTracksCeiling = settings.MaxPlaylistTracksCeiling
	// playlistBatchTracks and playlistZIPBatchTracks are the batch sizes of individual and ZIP
	// playlist delivery: each batch takes its own download slot and at most two are on disk. A ZIP
	// batch is also capped at about playlistZIPBatchBytes of average tracks of averageTrackSeconds,
	// so a lossless one holds fewer tracks (see playlistZIPBatchSize).
	playlistBatchTracks    = 10
	playlistZIPBatchTracks = 50
	playlistZIPBatchBytes  = 700 << 20
	averageTrackSeconds    = 240
	maxTitleLength         = 200
	maxParallelDownloads   = settings.MaxParallelDownloads
	maxStoredEntries       = 5000
	pendingURLTTL          = time.Hour
	// maxBatchLinks caps how many links from one message are downloaded together.
	maxBatchLinks = 5
	// Cap Telegram feedback on the priority lane so the next cancellation can run.
	cancelFeedbackTimeout = 2 * time.Second
)

var (
	urlPattern                 = regexp.MustCompile(`(?i)(https?://)?([\w-]+\.)*(youtube\.com|youtu\.be|spotify\.com|soundcloud\.com|music\.apple\.com|deezer\.com|tidal\.com|bandcamp\.com|vk\.com|vk\.ru|vkvideo\.ru|ok\.ru|music\.yandex\.|mixcloud\.com|audiomack\.com|newgrounds\.com)[\w/\-?=&%.#+@!~:]*`)
	newgroundsAudioPathPattern = regexp.MustCompile(`^/audio/listen/([0-9]+)/?$`)
	unsafeName                 = regexp.MustCompile(`[<>:"/\\|?*]`)
)

type deliveryReport struct {
	Delivered   int
	Failed      int
	Interrupted bool // Cancellation stopped delivery, rather than arriving after its result.
	// TooLarge lists the failed tracks that did not fit the Telegram upload limit; they are
	// answered with lighter formats instead of an error.
	TooLarge []downloadResult
	// Present only for one confirmed document containing every requested position.
	archive albumZIPDocument
}

func (r *deliveryReport) add(other deliveryReport) {
	r.Delivered += other.Delivered
	r.Failed += other.Failed
	r.Interrupted = r.Interrupted || other.Interrupted
	r.TooLarge = append(r.TooLarge, other.TooLarge...)
}

type pendingURL struct {
	moreQuery  string         // transient: full-search action for a private history match
	feedback   *cacheFeedback // transient; never persisted in delivery receipts
	operation  *mediaOperation
	confirmed  map[int]bool // original positions carried across a retry button
	URL        string
	ChatID     int64
	UserID     int64
	Preview    mediaPreview
	RangeStart int
	RangeEnd   int
	Delivery   string
	ExpiresAt  time.Time
	// Batch holds every link of a multi-link message; BatchPreviews mirrors it index by index.
	Batch         []string
	BatchPreviews []mediaPreview
	// Recognition stores the current Shazam result and its remaining alternatives
	// for the one-time "not that track" callback. It never contains the voice file.
	Recognition *recognizedTrack
}

type activeDownload struct {
	cancel context.CancelFunc
	chatID int64
	userID int64
}

type config = settings.Config

type app struct {
	bot           *tgbotapi.BotAPI
	downloader    *downloader
	inline        *inlineService
	ctx           context.Context
	cfg           config
	store         *store
	downloads     *queue.Gate
	editUploads   *queue.Gate
	lookups       *queue.Gate
	archives      *queue.Gate
	disk          *diskBudget
	limiter       *queue.RateLimiter
	inlineLimiter *queue.RateLimiter
	flights       flightGroup
	searches      searchCache
	sourceFlights sourceFlightGroup
	shortLinks    sharedFlights[mediaPreview]
	metrics       metricsCache
	pollStatus    *updatePollStatus
	receipts      sync.Map // normal update owner -> *deliveryReceipt
	errorReports  *errorReporter
	recognizer    musicRecognizer
	voiceFiles    tgbotapi.HTTPClient
	// cookieLoginCheck validates both authentication and media with one immutable cookie snapshot.
	cookieLoginCheck func(context.Context) cookieCheckResult

	mu           sync.Mutex
	langMu       sync.Mutex
	userLang     fifoCache[int64, languagePreference]
	userPref     fifoCache[int64, userPreference]
	albumZIPs    fifoCache[albumZIPKey, albumZIPDocument]
	lastTrace    fifoCache[int64, lastMediaTrace]
	tagPrompts   fifoCache[int64, tagPrompt]
	urls         map[string]pendingURL
	urlOrder     []string
	active       map[string]activeDownload
	activeUser   map[int64]bool
	cookieAlerts cookieAlertState
	notices      map[string]pendingNotice
	broadcasting bool
}

func newApp(ctx context.Context, bot *tgbotapi.BotAPI, downloader *downloader) *app {
	cfg := config{DownloadWorkers: maxParallelDownloads, LookupWorkers: 2, LookupQueueSize: 40, RateLimit: 12, RateWindow: time.Minute, CacheTTL: 180 * 24 * time.Hour, MaxFileSize: maxFileSize, MaxPlaylistTracks: maxPlaylistTracks}
	return newAppWithServices(ctx, bot, downloader, nil, cfg)
}

func newAppWithServices(ctx context.Context, bot *tgbotapi.BotAPI, downloader *downloader, state *store, cfg config) *app {
	if cfg.DownloadWorkers <= 0 {
		cfg.DownloadWorkers = maxParallelDownloads
	}
	if cfg.BatchDownloadWorkers <= 0 {
		cfg.BatchDownloadWorkers = settings.MaxBatchDownloadWorkers
	}
	if cfg.LookupWorkers <= 0 {
		cfg.LookupWorkers = 2
	}
	if cfg.RateLimit <= 0 {
		cfg.RateLimit = 12
	}
	if cfg.InlineRateLimit <= 0 {
		cfg.InlineRateLimit = 60
	}
	if cfg.RateWindow <= 0 {
		cfg.RateWindow = time.Minute
	}
	application := &app{
		bot:           bot,
		downloader:    downloader,
		ctx:           ctx,
		cfg:           cfg,
		store:         state,
		downloads:     queue.NewGate(cfg.DownloadWorkers, cfg.DownloadQueueSize),
		editUploads:   queue.NewGate(cfg.DownloadWorkers, 0),
		lookups:       queue.NewGate(cfg.LookupWorkers, cfg.LookupQueueSize),
		archives:      queue.NewGate(cfg.ArchiveWorkers, cfg.ArchiveQueueSize),
		limiter:       queue.NewRateLimiter(cfg.RateLimit, cfg.RateWindow),
		inlineLimiter: queue.NewRateLimiter(cfg.InlineRateLimit, cfg.RateWindow),
		recognizer:    &shazamRecognizer{python: firstNonEmpty(cfg.ShazamPython, "python3"), ffmpeg: "ffmpeg"},
		voiceFiles:    newVoiceFileClient(),
		urls:          make(map[string]pendingURL),
		active:        make(map[string]activeDownload),
		activeUser:    make(map[int64]bool),
	}
	if downloader != nil {
		application.cookieLoginCheck = downloader.checkCookieLogin
		application.disk = newDiskBudget(func() (int64, error) { return diskFree(downloader.downloadDir) }, cfg.DiskWarningBytes)
	}
	return application
}

func (a *app) handleUpdate(update tgbotapi.Update) bool {
	return a.handleJob(dispatchJob{update: update})
}

func (a *app) handleJob(job dispatchJob) (success bool) {
	update := job.update
	timing := updateTiming{received: job.received, handling: time.Now()}
	if a.ctx.Err() != nil {
		return false
	}
	var receipt *deliveryReceipt
	success = true
	defer func() {
		if recovered := recover(); recovered != nil {
			success = false
			log.Printf("Паника при обработке update %d: %v\n%s", update.UpdateID, recovered, debug.Stack())
		}
		if receipt != nil && receipt.failed {
			success = false
		}
		if a.ctx.Err() != nil {
			success = receipt.complete() || (receipt != nil && receipt.noticeDelivered)
		}
	}()
	// This menu is already in the persisted queue. It must not replace the
	// active delivery receipt, observe a new profile, or change preferences.
	if job.readOnly && privateMenu(update) {
		a.showInfoMenu(update.Message, a.langOrDefault(update.Message.From.ID))
		return true
	}
	if a.store != nil && update.UpdateID > 0 && !priorityUpdate(update) && (update.Message != nil || update.CallbackQuery != nil) {
		owner := updateOwnerKey(update)
		receipt = &deliveryReceipt{store: a.store, timing: timing, id: update.UpdateID, Confirmed: make(map[int]bool)}
		a.receipts.Store(owner, receipt)
		defer a.receipts.Delete(owner)
		if resumed, err := a.resumeDelivery(update, receipt); err != nil {
			log.Printf("Восстановить доставку %d: %v", update.UpdateID, err)
			return false
		} else if resumed {
			return true
		}
	}
	if update.Message != nil {
		if _, target, addressed := strings.Cut(update.Message.CommandWithAt(), "@"); addressed &&
			(a.bot == nil || !strings.EqualFold(target, a.bot.Self.UserName)) {
			// Commands addressed elsewhere must not trigger admin actions or the normal URL/search fallback.
			return true
		}
	}
	a.observeTelegramUsers(update)
	switch {
	case update.InlineQuery != nil:
		a.handleInlineQueryAt(update.InlineQuery, timing)
	case update.ChosenInlineResult != nil:
		a.handleChosenInlineResultAt(update.ChosenInlineResult, update.UpdateID, timing)
	case update.CallbackQuery != nil:
		a.handleCallback(update.CallbackQuery)
	case update.Message != nil:
		a.handleMessage(update.Message)
	}
	return success
}

func (a *app) handleMessage(message *tgbotapi.Message) {
	if message.From == nil || message.Chat == nil {
		return
	}
	userID := message.From.ID
	var lang string
	if message.Command() == "lastfm" && lastfmUnlinkArgs(message.CommandArguments()) {
		lang = a.lastfmUnlinkLanguage(message.From)
	} else {
		lang = a.observeLanguage(message.From, message.Chat.IsPrivate(), true)
	}
	if message.IsCommand() {
		if a.handleAdminCommand(message) {
			return
		}
		if !message.Chat.IsPrivate() && (message.Command() == "history" || message.Command() == "lastfm" || message.Command() == "edit") {
			a.sendText(message.Chat.ID, locale.Text("personal_private_only", lang), "", nil)
			return
		}
		handled := true
		switch message.Command() {
		case "start":
			a.sendText(message.Chat.ID, a.guideText("welcome", lang), "HTML", nil)
		case "language":
			a.sendText(message.Chat.ID, locale.ChooseLanguageText, "", languageKeyboard())
		case "help", "settings":
			a.showInfoMenu(message, lang)
		case "edit":
			a.startTagEdit(message, lang)
		case "history":
			a.sendHistory(message.Chat.ID, userID, lang)
		case "export", "cover":
			a.handleExportCommand(message, lang, message.Command() == "cover")
		case "lastfm":
			a.handleLastfmCommand(message, lang)
		case "notify":
			a.handleNotifyCommand(message, lang)
		default:
			handled = false
		}
		if handled {
			return
		}
	}
	if message.Chat.IsPrivate() && a.continueTagEdit(message, lang) {
		return
	}
	if message.Voice != nil && message.Chat.IsPrivate() {
		a.handleVoiceRecognition(message)
		return
	}
	if message.Audio != nil && message.Chat.IsPrivate() {
		a.handleAudioSearch(message)
		return
	}
	if message.Text == "" {
		return
	}
	// The message is classified before a rate-limit token is spent, so that ordinary group
	// conversation and ignored messages stay free.
	urls := detectURLs(message.Text, maxBatchLinks+1)
	if len(urls) >= 2 {
		if !a.allowUserRequest(message.Chat.ID, userID, lang) {
			return
		}
		a.handleIncomingBatch(message, urls, lang)
		return
	}
	if len(urls) == 1 {
		if !a.allowUserRequest(message.Chat.ID, userID, lang) {
			return
		}
		a.handleIncomingURL(message, urls[0], lang)
		return
	}
	if message.Chat.IsPrivate() {
		if strings.TrimSpace(message.Text) == "" {
			return
		}
		if !a.allowUserRequest(message.Chat.ID, userID, lang) {
			return
		}
		if tracks := pastedTracklist(message.Text); tracks != nil {
			a.presentPastedTracklist(message, tracks, lang)
			return
		}
		a.handlePrivateSearch(message, message.Text, lang)
		return
	}
	// In groups and supergroups text without a link is ordinary conversation: the bot only
	// searches when the message addresses it and stays silent otherwise.
	query, addressed := a.groupSearchQuery(message)
	if !addressed || strings.TrimSpace(query) == "" {
		return
	}
	if !a.allowUserRequest(message.Chat.ID, userID, lang) {
		return
	}
	a.handlePrivateSearch(message, query, lang)
}

// groupSearchQuery reports whether a group message explicitly addresses the bot and returns
// the search query left after removing the bot mention. A reply to one of the bot's own
// messages also addresses the bot; everything else is ordinary conversation.
func (a *app) groupSearchQuery(message *tgbotapi.Message) (string, bool) {
	if a.bot == nil {
		return "", false
	}
	if reply := message.ReplyToMessage; reply != nil && reply.From != nil && reply.From.ID == a.bot.Self.ID {
		return message.Text, true
	}
	for _, entity := range message.Entities {
		if entity.Type != "mention" || entity.Offset < 0 || entity.Length <= 0 {
			continue
		}
		start, end, ok := utf16ByteRange(message.Text, entity.Offset, entity.Length)
		// Only a mention of this bot counts; mentions of other users or bots never trigger a search.
		if !ok || !strings.EqualFold(message.Text[start:end], "@"+a.bot.Self.UserName) {
			continue
		}
		return strings.TrimSpace(strings.TrimSpace(message.Text[:start]) + " " + strings.TrimSpace(message.Text[end:])), true
	}
	return "", false
}

// utf16ByteRange converts Telegram entity offsets, which count UTF-16 code units, into Go
// byte offsets. It reports false when the entity does not sit on a rune boundary of text.
func utf16ByteRange(text string, offset, length int) (int, int, bool) {
	units, start, end := 0, -1, -1
	for i, r := range text {
		if units == offset {
			start = i
		}
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
		if start >= 0 && units >= offset+length {
			end = i + utf8.RuneLen(r)
			break
		}
	}
	if start < 0 || end < 0 {
		return 0, 0, false
	}
	return start, end, true
}

// handleAudioSearch turns a forwarded audio file into a title search using its
// performer/title tags or, failing that, its file name.
func (a *app) handleAudioSearch(message *tgbotapi.Message) {
	userID := message.From.ID
	lang, ok := a.getLang(userID)
	if !ok {
		a.sendText(message.Chat.ID, locale.ChooseLanguageText, "", languageKeyboard())
		return
	}
	if allowed, retry := a.limiter.Allow(userID); !allowed {
		if a.store != nil {
			a.store.increment(a.ctx, "rate_limited")
		}
		a.sendText(message.Chat.ID, locale.Text("rate_limited", lang, "seconds", strconv.Itoa(int(retry.Seconds())+1)), "", nil)
		return
	}
	query := audioSearchQuery(message.Audio)
	if query == "" {
		a.sendText(message.Chat.ID, locale.Text("audio_no_metadata", lang), "", nil)
		return
	}
	status := a.sendText(message.Chat.ID, locale.Text("searching_by_audio", lang), "HTML", nil)
	a.presentSearchResults(a.currentTiming(userID).begin("single", "audio"), message.Chat.ID, userID, query, lang, status, false, message.Audio.Duration)
}

// audioSearchQuery builds a search string from audio tags, falling back to the
// file name without its extension. It returns "" when nothing usable is present.
func audioSearchQuery(audio *tgbotapi.Audio) string {
	if audio == nil {
		return ""
	}
	query := strings.TrimSpace(strings.TrimSpace(audio.Performer) + " " + strings.TrimSpace(audio.Title))
	if query != "" {
		return query
	}
	name := strings.TrimSpace(audio.FileName)
	return strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
}

func (a *app) handleCallback(callback *tgbotapi.CallbackQuery) {
	if callback.From == nil {
		return
	}
	data := callback.Data
	downloadCancel := strings.HasPrefix(data, "cancel_download:")
	if downloadCancel || strings.HasPrefix(data, "inline_cancel:") {
		// Signal first. The callback acknowledges the request; only the job reports its outcome.
		var feedbackKey string
		if downloadCancel {
			feedbackKey = "download_inactive"
			if a.cancelActiveDownload(callback) {
				feedbackKey = "download_cancel_requested"
			}
		} else {
			a.handleInlineCancel(callback)
		}
		ctx, cancel := context.WithTimeout(a.ctx, cancelFeedbackTimeout)
		defer cancel()
		var text string
		if feedbackKey != "" {
			text = locale.Text(feedbackKey, a.langOrDefault(callback.From.ID))
		}
		a.answerCallback(ctx, callback, text)
		return
	}
	if strings.HasPrefix(data, "hist:") || strings.HasPrefix(data, "lfm:") || strings.HasPrefix(data, "lfs:") {
		if callback.Message == nil || callback.Message.Chat == nil || !callback.Message.Chat.IsPrivate() {
			a.answerCallback(context.Background(), callback, locale.Text("personal_private_only", a.langOrDefault(callback.From.ID)))
			return
		}
	}
	a.answerCallback(context.Background(), callback, "")
	if strings.HasPrefix(data, "lfm:") {
		a.handleLastfmCallback(callback)
		return
	}
	if !strings.HasPrefix(data, "setlang:") {
		a.observeLanguage(callback.From, callback.Message != nil && callback.Message.Chat != nil && callback.Message.Chat.IsPrivate(), true)
	}
	switch {
	case strings.HasPrefix(data, supportNoticeCallback):
		a.handleSupportNoticeDismiss(callback)
	case strings.HasPrefix(data, "help:"):
		a.handleHelpSection(callback)
	case data == "setlang:auto":
		lang := a.useTelegramLanguage(callback.From)
		a.safeEdit(callback, locale.Text("language_auto_changed", lang), "HTML", nil)
	case strings.HasPrefix(data, "setlang:"):
		lang := strings.TrimPrefix(data, "setlang:")
		if _, ok := locale.Languages[lang]; !ok {
			return
		}
		_, existed := a.getLang(callback.From.ID)
		a.setLang(callback.From.ID, lang)
		a.safeEdit(callback, locale.Text("language_changed", lang, "lang_name", locale.Languages[lang]), "HTML", nil)
		if !existed {
			a.sendText(callback.From.ID, a.guideText("welcome", lang), "HTML", nil)
		}
	case data == cookieCheckCallback:
		a.handleCookieCheck(callback)
	case strings.HasPrefix(data, "pref:"):
		a.handlePreferenceChoice(callback)
	case strings.HasPrefix(data, "hist:"):
		a.handleHistoryChoice(callback)
	case strings.HasPrefix(data, "cancel:"):
		a.handlePendingCancel(callback)
	case strings.HasPrefix(data, "delivery:"):
		a.handleDeliveryChoice(callback)
	case strings.HasPrefix(data, "ytmore:"):
		a.searchBeyondHistory(callback)
	case strings.HasPrefix(data, "pick:"):
		a.handleSearchPick(callback)
	case strings.HasPrefix(data, "range:"):
		a.handleRangeChoice(callback)
	case strings.HasPrefix(data, "dl:"):
		a.handleDownload(callback)
	case strings.HasPrefix(data, "recognition_retry:"):
		a.handleRecognitionRetry(callback)
	case strings.HasPrefix(data, "export:"):
		a.handleExportCallback(callback)
	case strings.HasPrefix(data, "cover:"):
		a.handleCoverCallback(callback)
	case strings.HasPrefix(data, "lfs:"):
		a.handleLastfmPick(callback)
	case strings.HasPrefix(data, notifyCallback):
		a.handleNotifyCallback(callback)
	case strings.HasPrefix(data, noticeConfirmCallback):
		a.handleNoticeConfirm(callback)
	case strings.HasPrefix(data, errorReportCallback):
		a.handleErrorReportCallback(callback)
	}
}

func (a *app) handleDownload(callback *tgbotapi.CallbackQuery) {
	parts := strings.SplitN(callback.Data, ":", 4)
	if len(parts) != 4 {
		return
	}
	format, quality, urlKey := parts[1], parts[2], parts[3]
	if !validDownloadOption(format, quality) {
		return
	}
	lang := a.langOrDefault(callback.From.ID)
	chatID := callback.From.ID
	if callback.Message != nil && callback.Message.Chat != nil {
		chatID = callback.Message.Chat.ID
	}
	a.startDownload(callback.From.ID, chatID, urlKey, format, quality, lang, callback)
}

// startDownload runs the download flow for a stored pending URL. When callback is nil
// (a default format was applied without a button press) status updates go to a fresh
// message instead of editing the callback message.
func (a *app) startDownload(userID, chatID int64, urlKey, format, quality, lang string, callback *tgbotapi.CallbackQuery) {
	if !validDownloadOption(format, quality) {
		return
	}
	showStatus := func(text, parseMode string, markup *tgbotapi.InlineKeyboardMarkup) *tgbotapi.Message {
		if callback != nil {
			return a.safeEdit(callback, text, parseMode, markup)
		}
		return a.sendText(chatID, text, parseMode, markup)
	}
	pending, ok := a.selectURL(urlKey, userID, chatID)
	// A format callback must not skip the range step on a long playlist.
	if callback != nil && ok && pending.exceedsPlaylistLimit(a.cfg.MaxPlaylistTracks) {
		return
	}
	if ok && needsDeliveryChoice(pending) && !a.playlistSelectionOversized(pending, format, quality) {
		prompt := locale.Text("choose_delivery", lang)
		if len(pending.Batch) > 0 {
			prompt = locale.Text("choose_delivery_batch", lang, "count", strconv.Itoa(len(pending.Batch)))
		} else {
			prompt += "\n\n" + selectionEstimate(pending, format, quality, lang)
		}
		if showStatus(prompt, "HTML", deliveryKeyboard(urlKey, format, quality, lang)) != nil {
			a.waitForChoice(urlKey)
		}
		return
	}
	if !a.beginUserDownload(userID) {
		a.sendText(chatID, locale.Text("user_download_active", lang), "", nil)
		return
	}
	defer a.finishUserDownload(userID)
	a.downloadForActiveUser(userID, chatID, urlKey, format, quality, lang, callback)
}

// downloadForActiveUser keeps the per-user slot held when recognition proceeds straight to
// downloading. The caller must have acquired it with beginUserDownload.
func (a *app) downloadForActiveUser(userID, chatID int64, urlKey, format, quality, lang string, callback *tgbotapi.CallbackQuery) {
	showStatus := func(text, parseMode string, markup *tgbotapi.InlineKeyboardMarkup) *tgbotapi.Message {
		if callback != nil {
			return a.safeEdit(callback, text, parseMode, markup)
		}
		return a.sendText(chatID, text, parseMode, markup)
	}
	pending, ok := a.popURL(urlKey, userID, chatID)
	if !ok {
		a.sendText(userID, locale.Text("action_unavailable", lang), "", nil)
		return
	}
	url := pending.URL
	historyStarted := time.Now()
	historyStatus := "failed"
	historyError := ""
	historyKey := ""
	historyTitle, historyArtist := pending.Preview.Title, pending.Preview.Artist
	setDeliveredTrack := func(key, title, artist string) {
		historyKey = firstNonEmpty(key, historyKey)
		historyTitle = firstNonEmpty(title, historyTitle)
		historyArtist = firstNonEmpty(artist, historyArtist)
	}
	if !pending.Preview.IsPlaylist && len(pending.Batch) == 0 {
		historyKey = sourceCacheKey(pending.Preview.Extractor, pending.Preview.SourceID, format, quality)
		if historyKey == "" {
			historyKey = generalCacheKey(url, format, quality)
		}
	}
	starting := a.appliedPreferenceHint(userID, format, quality, lang) + locale.Text("download_starting", lang)
	status := showStatus(starting, "HTML", nil)

	cancelKey, err := randomID()
	if err != nil {
		a.reportError(errorReport{Stage: "download", ChatID: chatID, UserID: userID, URL: url, Error: "randomID: " + err.Error()})
		a.sendText(chatID, locale.Text("download_error", lang, "error", locale.Text("internal_id_error", lang)), "HTML", nil)
		return
	}
	parent := a.ctx
	receipt := a.receiptFor(userID)
	if len(pending.confirmed) > 0 {
		if receipt == nil {
			receipt = &deliveryReceipt{store: a.store}
		}
		receipt.Confirmed = maps.Clone(pending.confirmed)
	}
	if receipt != nil {
		receipt.Pending, receipt.Format, receipt.Quality = pending, format, quality
		receipt.Pending.Recognition = nil
		if err := receipt.save(); err != nil {
			log.Printf("Начать доставку %d: %v", receipt.id, err)
			receipt.failed = true
			return
		}
		parent = context.WithValue(parent, receiptKey{}, receipt)
	}
	downloadCtx, cancel := context.WithCancel(parent)
	operation := pending.operation
	if operation == nil {
		mode := "single"
		if len(pending.Batch) > 0 {
			mode = "batch"
		} else if pending.Preview.IsPlaylist {
			mode = "playlist"
		}
		operation = a.currentTiming(userID).begin(mode, "other")
	} else {
		operation = operation.selected(a.currentTiming(userID))
	}
	operation.configure(pending, format, quality)
	downloadCtx = withMediaOperation(downloadCtx, operation)
	defer func() {
		ok := historyStatus == "delivered" || historyStatus == "partial"
		a.finishMedia(downloadCtx, userID, sourceHost(url), ok)
	}()
	var confirmedBeforeCancel int
	markCancelled := func(confirmed int) {
		confirmedBeforeCancel = confirmed
		historyStatus = "cancelled"
		historyError = fmt.Sprintf("%v; confirmed deliveries: %d", context.Canceled, confirmed)
	}
	defer func() {
		if a.store != nil {
			a.store.recordDownload(a.ctx, userID, sourceHost(url), format+":"+quality, historyStatus, time.Since(historyStarted), historyError, historyKey, historyTitle, historyArtist)
			switch historyStatus {
			case "delivered":
				a.store.increment(a.ctx, "downloads_ok")
			case "partial":
				a.store.increment(a.ctx, "downloads_partial")
			case "failed", "delivery_failed":
				a.store.increment(a.ctx, "downloads_failed")
			case "cancelled":
				a.store.increment(a.ctx, "downloads_cancelled")
			}
		}
		switch historyStatus {
		case "delivered", "partial":
			a.deleteStatusMessage(status)
			a.maybeSendSupportNotice(chatID, userID, lang)
		case "too_large":
			a.deleteStatusMessage(status)
		case "cancelled":
			a.showCancelledDownload(chatID, status, lang, confirmedBeforeCancel)
		}
	}()
	a.mu.Lock()
	a.active[cancelKey] = activeDownload{cancel: cancel, chatID: chatID, userID: userID}
	a.mu.Unlock()
	// A delayed keyboard may still be cancelled using the old status button.
	// Only the cancellation handle survives; the user and worker slots do not.
	var deferredFeedback bool
	releaseCancel := func() {
		a.mu.Lock()
		delete(a.active, cancelKey)
		a.mu.Unlock()
		cancel()
	}
	defer func() {
		if !deferredFeedback {
			releaseCancel()
		}
	}()
	if status != nil {
		edit := tgbotapi.NewEditMessageTextAndMarkup(status.Chat.ID, status.MessageID, starting, *downloadCancelKeyboard(cancelKey, lang))
		edit.ParseMode = "HTML"
		if sent, sendErr := telegram.Send(a.bot, edit); sendErr == nil {
			status = &sent
		}
	}
	reporter := newStatusReporter(downloadCtx, a, status, lang, cancelKey)
	stopProgress := func() {
		if status != nil && reporter.close() == nil {
			status = nil
			// A late progress edit can still overwrite the callback message.
			callback = nil
		}
	}
	defer stopProgress()
	finishCacheStatus := func(key string, markup *tgbotapi.InlineKeyboardMarkup) {
		stopProgress()
		feedback := &cacheFeedback{cancel: cancel, chatID: chatID, text: locale.Text(key, lang), markup: markup}
		if status != nil {
			feedback.messageID = status.MessageID
		}
		if markup == nil {
			_ = feedback.send(a.ctx, a.bot)
			return
		}
		deferredFeedback = a.tryCacheFeedback(downloadCtx, urlKey, userID, pending.ExpiresAt, feedback, releaseCancel)
	}
	downloadCtx = withStatusReporter(downloadCtx, reporter)

	finishDelivery := func(report deliveryReport, err error) bool {
		if report.Interrupted || errors.Is(err, context.Canceled) {
			markCancelled(report.Delivered)
			return false
		}
		historyStatus, historyError = deliveryStatus(report), deliveryError(report)
		if err != nil {
			historyStatus, historyError = "delivery_failed", err.Error()
			if report.Delivered > 0 {
				historyStatus = "partial"
			} else if errors.Is(err, queue.ErrFull) {
				historyStatus = "queue_full"
			}
		}
		return true
	}
	showDiskShortage := func(report deliveryReport) {
		historyError = errDiskFull.Error()
		a.reportError(errorReport{Stage: "disk", ChatID: chatID, UserID: userID, URL: url, Format: format + " " + quality, Error: historyError})
		if report.Delivered > 0 {
			a.sendText(chatID, locale.Text("disk_busy_partial", lang, "sent", strconv.Itoa(report.Delivered)), "", nil)
		} else {
			a.restoreURL(urlKey, pending)
			if !pending.Preview.IsPlaylist && len(pending.Batch) == 0 {
				finishCacheStatus("disk_busy", formatKeyboard(urlKey, lang))
			} else {
				stopProgress()
				showStatus(locale.Text("disk_busy", lang), "", formatKeyboard(urlKey, lang))
			}
		}
	}
	if len(pending.Batch) > 0 {
		report, batchErr := a.downloadBatch(downloadCtx, chatID, pending, format, quality, lang, status, reporter)
		if !finishDelivery(report, batchErr) {
			return
		}
		if batchErr != nil && !errors.Is(batchErr, errDeliveryReported) {
			if errors.Is(batchErr, queue.ErrFull) {
				a.restoreURL(urlKey, pending)
				showStatus(locale.Text("queue_full", lang), "", formatKeyboard(urlKey, lang))
			} else if errors.Is(batchErr, errDiskFull) {
				showDiskShortage(report)
			} else {
				a.handleQueueError(chatID, lang, batchErr, errorReport{Stage: "batch", UserID: userID, Format: format + " " + quality})
			}
			return
		}
		a.offerLighterFormats(chatID, userID, report.TooLarge, format, quality, pending.Delivery, lang, nil)
		return
	}
	if !pending.Preview.IsPlaylist {
		reporter.stage(locale.Text("stage_cache", lang))
		if handled, delivered, tooLarge, cacheErr := a.tryCachedDownload(downloadCtx, chatID, pending, format, quality, lang, func(position int) {
			reporter.stage(locale.Text("queued", lang, "position", strconv.Itoa(position)))
		}, reporter); handled {
			switch {
			case delivered != nil:
				setDeliveredTrack(delivered.Key, delivered.Title, delivered.Artist)
				historyStatus = "delivered"
			case tooLarge:
				historyStatus = "too_large"
			case errors.Is(cacheErr, context.Canceled):
				markCancelled(0)
			case errors.Is(cacheErr, errDiskFull):
				showDiskShortage(deliveryReport{})
			case errors.Is(cacheErr, queue.ErrFull):
				historyStatus, historyError = "queue_full", queue.ErrFull.Error()
				a.restoreURL(urlKey, pending)
				finishCacheStatus("queue_full", formatKeyboard(urlKey, lang))
			case cacheErr != nil:
				key := "cache_prepare_failed"
				if code, ok := cacheErr.(vkVideoError); ok {
					key = string(code)
				} else if errors.Is(cacheErr, errCacheDelivery) {
					key = "cache_delivery_unconfirmed"
				}
				historyError = cacheErr.Error()
				finishCacheStatus(key, nil)
			}
			return
		}
	}
	var earlyOversized []downloadResult
	playlistStart := max(pending.RangeStart, 1)
	playlistCount := selectedTrackCount(pending)
	playlistEnd := playlistStart + playlistCount - 1
	if pending.Preview.IsPlaylist {
		earlyOversized = a.oversizedSnapshotTracks(downloadCtx, pending, playlistStart, playlistEnd, format, quality)
		if len(earlyOversized) > 0 && len(earlyOversized) == playlistCount {
			historyStatus = "too_large"
			a.offerLighterFormats(chatID, userID, earlyOversized, format, quality, pending.Delivery, lang, nil)
			return
		}
		if len(earlyOversized) > 0 {
			a.sendText(chatID, locale.Text("playlist_size_preflight", lang, "count", strconv.Itoa(len(earlyOversized)), "format", formatName(format, quality), "limit", humanSize(a.fileLimit(), lang)), "", nil)
		}
	}
	if batchedPlaylistDelivery(pending, format, quality) || (playlistCount <= playlistBatchTracks && a.streamablePlaylist(pending)) {
		var report deliveryReport
		var batchErr error
		if pending.Delivery == "zip" {
			report, batchErr = a.downloadAndSendPlaylistZIPs(downloadCtx, chatID, pending, format, quality, lang, reporter)
		} else {
			report, batchErr = a.downloadAndSendPlaylistBatches(downloadCtx, chatID, pending, format, quality, lang, status, reporter)
		}
		if !finishDelivery(report, batchErr) {
			return
		}
		if batchErr == nil {
			a.offerLighterFormats(chatID, userID, report.TooLarge, format, quality, pending.Delivery, lang, nil)
		} else {
			if errors.Is(batchErr, queue.ErrFull) {
				if report.Delivered == 0 {
					a.restoreURL(urlKey, pending)
					stopProgress()
					showStatus(locale.Text("queue_full", lang), "", formatKeyboard(urlKey, lang))
				} else {
					a.sendText(chatID, locale.Text("queue_full", lang), "", nil)
				}
				return
			}
			if errors.Is(batchErr, errDeliveryReported) {
				return
			}
			if errors.Is(batchErr, errDiskFull) {
				showDiskShortage(report)
				return
			}
			a.checkDownloadCookieFailure(batchErr.Error(), sourceHost(url))
			a.reportError(errorReport{Stage: "playlist", ChatID: chatID, UserID: userID, URL: url, Format: format + " " + quality, Error: batchErr.Error()})
			a.sendText(chatID, locale.Text("download_error", lang, "error", html.EscapeString(batchErr.Error())), "HTML", nil)
		}
		return
	}
	key, reuseZIP := a.albumKey(downloadCtx, pending, format, quality)
	if reuseZIP && len(earlyOversized) == 0 {
		if handled, sendErr := a.tryAlbumZIP(downloadCtx, key, pending, format, lang); handled {
			if sendErr != nil {
				finishDelivery(deliveryReport{}, sendErr)
			} else {
				historyStatus = "delivered"
			}
			return
		}
	}
	var trackStarted, lastProgress time.Time
	reporter.stage(locale.Text("stage_source", lang))
	queued := func(position int) {
		if status != nil {
			a.editStatusMessage(status, locale.Text("queued", lang, "position", strconv.Itoa(position)))
		}
	}
	progress := func(current, total int) {
		if trackStarted.IsZero() {
			trackStarted = time.Now()
		}
		if status == nil || time.Since(lastProgress) < time.Second {
			return
		}
		lastProgress = time.Now()
		eta := locale.Text("eta_calculating", lang)
		finished := current - 1
		if finished > 0 && current <= total {
			remaining := time.Duration(float64(time.Since(trackStarted)) * float64(total-current) / float64(finished))
			eta = formatETA(remaining, lang)
		}
		text := locale.Text("download_progress", lang, "current", strconv.Itoa(current), "total", strconv.Itoa(total), "eta", eta)
		edit := tgbotapi.NewEditMessageTextAndMarkup(status.Chat.ID, status.MessageID, text, *downloadCancelKeyboard(cancelKey, lang))
		edit.ParseMode = "HTML"
		if _, err := telegram.Send(a.bot, edit); err != nil {
			log.Printf("Не удалось обновить прогресс загрузки: %v", err)
		}
	}
	var results []downloadResult
	// Use the selected IDs even when the entire album fits in one ZIP. The
	// snapshot path can prepare tracks concurrently and materialize local
	// copies; a bare Telegram file_id is never an archive member.
	albumZIP := pending.Preview.IsPlaylist && pending.Delivery == "zip" && playlistCount > playlistZIPThreshold
	prepareStarted := time.Now()
	if pending.Preview.IsPlaylist && hasPlaylistSnapshot(pending.Preview, playlistStart, playlistEnd) {
		results, err = a.downloadPlaylistRange(downloadCtx, pending, format, quality, lang, playlistStart, playlistEnd, reporter)
	} else {
		results, err = a.runDownloadRangeQueuedWithPreview(downloadCtx, url, format, quality, pending.RangeStart, pending.RangeEnd, pending.Preview, queued, progress)
	}
	if albumZIP {
		logMediaStageContext(downloadCtx, "zip_prepare", sourceHost(url), prepareStarted, 0, err == nil, "mode", "zip")
	}
	setDeliveryPositions(results, playlistStart)
	if err != nil && (!errors.Is(err, errDiskFull) || len(results) == 0) {
		historyError = err.Error()
		if errors.Is(err, context.Canceled) {
			markCancelled(0)
			return
		}
		if errors.Is(err, errDiskFull) {
			showDiskShortage(deliveryReport{})
			return
		}
		if errors.Is(err, queue.ErrFull) {
			historyStatus = "queue_full"
			a.restoreURL(urlKey, pending)
			showStatus(locale.Text("queue_full", lang), "", formatKeyboard(urlKey, lang))
			return
		}
		var tooLarge playlistTooLargeError
		if errors.As(err, &tooLarge) {
			a.sendText(chatID, locale.Text("playlist_too_large", lang, "count", strconv.Itoa(tooLarge.Count), "limit", strconv.Itoa(tooLarge.Limit)), "", nil)
			return
		}
		log.Printf("Ошибка загрузки source=%s user_id=%d: %v", sourceHost(url), userID, err)
		a.checkDownloadCookieFailure(err.Error(), sourceHost(url))
		a.reportError(errorReport{Stage: "download", ChatID: chatID, UserID: userID, URL: url, Format: format + " " + quality, Error: err.Error()})
		a.sendText(chatID, locale.Text("download_error", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
		return
	}
	if len(results) == 0 || allFailed(results) {
		a.downloader.clearSessions(results)
		if downloadCtx.Err() != nil {
			markCancelled(0)
			return
		}
		oversized := tooLargeResults(results)
		if len(results) > 0 && len(oversized) == len(results) {
			historyStatus = "too_large"
			a.offerLighterFormats(chatID, userID, oversized, format, quality, pending.Delivery, lang, singleRequest(pending))
			return
		}
		reason := locale.Text("unknown_error", lang)
		for _, result := range results {
			if result.Error != "" && !result.TooLarge {
				reason = result.Error
				break
			}
		}
		a.checkDownloadCookieFailure(reason, sourceHost(url))
		a.reportError(errorReport{Stage: "download", ChatID: chatID, UserID: userID, URL: url, Format: format + " " + quality, Error: reason})
		historyError = reason
		a.sendText(chatID, locale.Text("nothing_downloaded", lang, "error", localizedMediaError(reason, lang)), "", nil)
		a.offerLighterFormats(chatID, userID, oversized, format, quality, pending.Delivery, lang, nil)
		return
	}
	var report deliveryReport
	var deliveryErr error
	// An unavailable track must not turn a requested ZIP into separate messages.
	if albumZIP {
		_, releaseArchive, queueErr := a.archives.AcquireNotify(downloadCtx, func(position int) {
			a.editStatusMessage(status, locale.Text("archive_queued", lang, "position", strconv.Itoa(position)))
		})
		if queueErr != nil {
			a.downloader.clearSessions(results)
			if finishDelivery(report, queueErr) {
				a.restoreURL(urlKey, pending)
				a.handleQueueError(chatID, lang, queueErr, errorReport{Stage: "archive", UserID: userID, URL: url, Format: format + " " + quality})
			}
			return
		}
		defer releaseArchive()
		report, deliveryErr = a.sendZIPArchives(downloadCtx, chatID, results, format, lang, nil, reporter)
		if reuseZIP && err == nil && deliveryErr == nil && report.Delivered == playlistCount && report.Failed == 0 {
			a.rememberAlbumZIP(key, report.archive, pending, format, quality, results)
		}
	} else {
		reporter.stage(locale.Text("stage_prepare", lang))
		report, deliveryErr = a.sendResultsIndividuallyWithSummary(chatID, results, format, lang, err == nil, reporter)
	}
	deliveryErr = firstError(deliveryErr, err)
	if finishDelivery(report, deliveryErr) {
		if historyStatus == "delivered" && !pending.Preview.IsPlaylist && len(results) == 1 {
			result := results[0]
			setDeliveredTrack(result.CacheKey, result.Title, result.Artist)
		}
		if errors.Is(deliveryErr, errDiskFull) {
			showDiskShortage(report)
			return
		}
		a.offerLighterFormats(chatID, userID, report.TooLarge, format, quality, pending.Delivery, lang, singleRequest(pending))
	}
}

// singleRequest returns the request itself when it is a single track, so that the lighter-format
// buttons reuse it; a playlist or a batch is retried by the links of its oversized tracks.
func singleRequest(pending pendingURL) *pendingURL {
	if pending.Preview.IsPlaylist || len(pending.Batch) > 0 {
		return nil
	}
	return &pending
}

func (a *app) downloadAndSendPlaylistBatches(ctx context.Context, chatID int64, pending pendingURL, format, quality, lang string, status *tgbotapi.Message, reporter *statusReporter) (deliveryReport, error) {
	var report deliveryReport
	var err error
	if a.streamablePlaylist(pending) {
		report, err = a.streamPlaylist(ctx, chatID, pending, format, quality, lang, reporter)
	} else {
		report, err = a.downloadPlaylistBatches(ctx, pending, format, quality, lang, reporter, playlistBatchTracks, func(ctx context.Context, _ playlistPart, results []downloadResult) (deliveryReport, error) {
			// The files are now read-only. A stale file_id can reserve its own retry.
			diskScopeFrom(ctx).lease.release()
			return a.sendResultsIndividuallyWithSummary(chatID, results, format, lang, false, reporter)
		})
	}
	if err != nil {
		return report, err
	}
	a.sendPlaylistSummary(chatID, report, lang)
	return report, nil
}

// downloadAndSendPlaylistZIPs delivers a long playlist selection as archives batch by batch, so
// its files never pile up on disk; each batch waits for an archive slot of its own.
func (a *app) downloadAndSendPlaylistZIPs(ctx context.Context, chatID int64, pending pendingURL, format, quality, lang string, reporter *statusReporter) (deliveryReport, error) {
	report, err := a.downloadPlaylistBatches(ctx, pending, format, quality, lang, reporter, playlistZIPBatchSize(format, quality), func(ctx context.Context, batch playlistPart, results []downloadResult) (deliveryReport, error) {
		if allFailed(results) {
			return a.sendZIPArchives(ctx, chatID, results, format, lang, &batch, reporter)
		}
		_, releaseArchive, err := a.archives.AcquireNotify(ctx, func(position int) {
			reporter.stage(locale.Text("archive_queued", lang, "position", strconv.Itoa(position)))
		})
		if err != nil {
			a.downloader.clearSessions(results)
			return deliveryReport{}, err
		}
		defer releaseArchive()
		reporter.stage(locale.Text("zip_batch", lang, "start", strconv.Itoa(batch.start), "end", strconv.Itoa(batch.end), "total", strconv.Itoa(batch.last)))
		return a.sendZIPArchives(ctx, chatID, results, format, lang, &batch, reporter)
	})
	if err != nil {
		return report, err
	}
	a.sendPlaylistSummary(chatID, report, lang)
	return report, nil
}

// downloadPlaylistBatches downloads the selected tracks of a playlist in batches of size tracks
// and hands each batch to deliver while the next one downloads, so at most two batches are on
// disk at once. Native ranges reserve part space before taking download slots.
// Track-wise parts admit actual writers only, after cache/flight lookup.
func (a *app) downloadPlaylistBatches(ctx context.Context, pending pendingURL, format, quality, lang string, reporter *statusReporter, size int, deliver func(context.Context, playlistPart, []downloadResult) (deliveryReport, error)) (deliveryReport, error) {
	start, end := pending.RangeStart, pending.RangeEnd
	if start <= 0 {
		start = 1
	}
	if end <= 0 || end > pending.Preview.TrackCount {
		end = pending.Preview.TrackCount
	}
	type playlistBatch struct {
		tracks  playlistPart
		results []downloadResult
		err     error
		lease   *diskLease
	}
	pipelineCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pipelineCtx = withStatusReporter(pipelineCtx, reporter)
	batches := make(chan playlistBatch)
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		defer close(batches)
		native := !searchedTracklist(pending.Preview) && len(pending.Preview.PlaylistSnapshot) == 0 && !argsHaveYouTubeTarget([]string{"--", pending.URL})
		if native {
			pending.Preview.listing = &playlistListing{}
		}
		for batchStart := start; batchStart <= end; {
			batchEnd := min(batchStart+size-1, end)
			if native && pending.Delivery == "individual" && batchStart == start && size == playlistBatchTracks && batchEnd < end {
				batchEnd = batchStart + firstPlaylistGroup - 1
			}
			part := playlistPart{start: batchStart, end: batchEnd, last: end}
			var lease *diskLease
			var err error
			trackwise := searchedTracklist(pending.Preview) || hasPlaylistSnapshot(pending.Preview, batchStart, batchEnd)
			if !trackwise {
				lease, err = a.disk.acquire(pipelineCtx, diskBatchFactor*estimateSelectionBytes(pending.Preview, batchStart, batchEnd, format, quality), func() {
					reporter.stage(locale.Text("disk_wait", lang, "start", strconv.Itoa(batchStart), "end", strconv.Itoa(batchEnd), "total", strconv.Itoa(end)))
				})
			}
			if err != nil {
				select {
				case batches <- playlistBatch{tracks: part, err: err}:
				case <-pipelineCtx.Done():
				}
				return
			}
			reporter.stage(locale.Text("download_batch", lang, "start", strconv.Itoa(batchStart), "end", strconv.Itoa(batchEnd), "total", strconv.Itoa(end)))
			results, err := a.downloadPlaylistRange(lease.bind(pipelineCtx), pending, format, quality, lang, batchStart, batchEnd, reporter)
			setDeliveryPositions(results, batchStart)
			batch := playlistBatch{tracks: part, results: results, err: err, lease: lease}
			select {
			case batches <- batch:
			case <-pipelineCtx.Done():
				a.downloader.clearSessions(results)
				lease.release()
				return
			}
			batchStart = batchEnd + 1
			if err != nil && (!trackwise || !errors.Is(err, errDiskFull) || len(results) == 0) {
				return
			}
		}
	}()
	defer func() {
		cancel()
		<-producerDone
	}()
	report := deliveryReport{}
	var diskErr error
	for batch := range batches {
		if batch.err != nil && (!errors.Is(batch.err, errDiskFull) || len(batch.results) == 0) {
			a.downloader.clearSessions(batch.results)
			batch.lease.release()
			return report, batch.err
		}
		delivered, err := deliver(batch.lease.bind(pipelineCtx), batch.tracks, batch.results)
		batch.lease.release()
		report.add(delivered)
		// A refused file_id fallback is local to one track. Unlike a ZIP
		// failure it does not prevent delivery of the next prepared part.
		if err != nil && (pending.Delivery == "zip" || !errors.Is(err, errDiskFull)) {
			return report, err
		}
		if err != nil || batch.err != nil {
			diskErr = errDiskFull
		}
		if batch.tracks.end == end && !delivered.Interrupted {
			// The final part reached a result; a late cancel cannot undo it.
			return report, diskErr
		}
		if err := pipelineCtx.Err(); err != nil {
			return report, err
		}
	}
	return report, firstError(pipelineCtx.Err(), diskErr)
}

func (a *app) sendPlaylistSummary(chatID int64, report deliveryReport, lang string) {
	summary := locale.Text("all_sent_summary", lang, "sent", strconv.Itoa(report.Delivered), "total", strconv.Itoa(report.Delivered+report.Failed))
	if report.Failed > 0 {
		summary += locale.Text("some_failed_suffix", lang)
	}
	a.sendText(chatID, summary, "", nil)
}

// batchedPlaylistDelivery reports whether a playlist selection is downloaded and sent in
// batches: individual files beyond one media group, archives beyond one ZIP batch, and every
// selection of a searched tracklist, which only the batch pipeline can download.
func batchedPlaylistDelivery(pending pendingURL, format, quality string) bool {
	if !pending.Preview.IsPlaylist || len(pending.Batch) > 0 {
		return false
	}
	if searchedTracklist(pending.Preview) {
		return true
	}
	switch pending.Delivery {
	case "individual":
		return selectedTrackCount(pending) > playlistZIPThreshold
	case "zip":
		return selectedTrackCount(pending) > playlistZIPBatchSize(format, quality)
	}
	return false
}

func deliveryStatus(report deliveryReport) string {
	if report.Delivered > 0 && report.Failed == 0 {
		return "delivered"
	}
	if report.Delivered > 0 {
		return "partial"
	}
	if report.Failed > 0 && report.Failed == len(report.TooLarge) {
		return "too_large"
	}
	return "delivery_failed"
}

func deliveryError(report deliveryReport) string {
	if report.Failed == 0 {
		return ""
	}
	return fmt.Sprintf("не доставлено треков: %d", report.Failed)
}

// needsDeliveryChoice reports whether the user must pick ZIP or individual delivery before the
// download starts: large playlist selections and every multi-link batch (a batch is at most
// maxBatchLinks links, so it never reaches playlistZIPThreshold and gets its own rule).
func needsDeliveryChoice(pending pendingURL) bool {
	if pending.Delivery != "" {
		return false
	}
	if len(pending.Batch) > 0 {
		return len(pending.Batch) > 1
	}
	return pending.Preview.IsPlaylist && selectedTrackCount(pending) > playlistZIPThreshold
}

// selectionEstimate tells the size of a playlist selection in the chosen format before it is
// downloaded, and suggests MP3 for a long lossless one.
func selectionEstimate(pending pendingURL, format, quality, lang string) string {
	start := max(pending.RangeStart, 1)
	end := start + selectedTrackCount(pending) - 1
	count := strconv.Itoa(selectedTrackCount(pending))
	text := locale.Text("selection_estimate", lang, "size", humanSize(estimateSelectionBytes(pending.Preview, start, end, format, quality), lang), "format", formatName(format, quality), "count", count)
	if strings.EqualFold(format, "flac") && selectedTrackCount(pending) > playlistZIPBatchTracks {
		text += "\n" + locale.Text("selection_estimate_lossless", lang, "size", humanSize(estimateSelectionBytes(pending.Preview, start, end, "mp3", "320"), lang))
	}
	return text
}

func selectedTrackCount(pending pendingURL) int {
	if len(pending.Batch) > 0 {
		return len(pending.Batch)
	}
	if !pending.Preview.IsPlaylist {
		return 1
	}
	start, end := pending.RangeStart, pending.RangeEnd
	if start <= 0 {
		start = 1
	}
	if end <= 0 || end > pending.Preview.TrackCount {
		end = pending.Preview.TrackCount
	}
	if end < start {
		return 0
	}
	return end - start + 1
}

// handlePreferenceChoice stores "pref:<format>:<quality>" or "pref:ask" as the user's default.
func (a *app) handlePreferenceChoice(callback *tgbotapi.CallbackQuery) {
	lang := a.langOrDefault(callback.From.ID)
	format, quality := "", ""
	if callback.Data != "pref:ask" {
		parts := strings.SplitN(callback.Data, ":", 3)
		if len(parts) != 3 || !validDownloadOption(parts[1], parts[2]) {
			return
		}
		format, quality = parts[1], parts[2]
	}
	if err := a.setPreference(callback.From.ID, format, quality); err != nil {
		log.Printf("Не удалось сохранить настройки user_id=%d: %v", callback.From.ID, err)
		a.safeEdit(callback, locale.Text("download_error", lang, "error", locale.Text("unknown_error", lang)), "HTML", nil)
		return
	}
	a.safeEdit(callback, locale.Text("settings_saved", lang, "value", preferenceLabel(format, quality, lang)), "HTML", nil)
}

const historyLimit = 10

// sendHistory lists the user's recent cached downloads with one re-delivery button per item.
func (a *app) sendHistory(chatID, userID int64, lang string) {
	var items []historyItem
	if a.store != nil {
		var err error
		if items, err = a.store.recentDownloads(a.ctx, userID, historyLimit); err != nil {
			log.Printf("Не удалось прочитать историю user_id=%d: %v", userID, err)
		}
	}
	if len(items) == 0 {
		a.sendText(chatID, locale.Text("history_empty", lang), "HTML", nil)
		return
	}
	a.sendText(chatID, historyText(items, lang), "HTML", historyKeyboard(items, lang))
}

// handleHistoryChoice re-sends a cached track from "hist:<id>" or clears the history on "hist:clear".
// History never starts a new download: an expired cache entry only asks for the link again.
func (a *app) handleHistoryChoice(callback *tgbotapi.CallbackQuery) {
	if a.store == nil {
		return
	}
	userID := callback.From.ID
	lang := a.langOrDefault(userID)
	chatID := userID
	if callback.Message != nil && callback.Message.Chat != nil {
		chatID = callback.Message.Chat.ID
	}
	payload := strings.TrimPrefix(callback.Data, "hist:")
	if payload == "clear" {
		if err := a.store.clearHistory(a.ctx, userID); err != nil {
			log.Printf("Не удалось очистить историю user_id=%d: %v", userID, err)
			a.safeEdit(callback, locale.Text("download_error", lang, "error", locale.Text("unknown_error", lang)), "HTML", nil)
			return
		}
		a.forgetAlbumZIPs(userID)
		a.safeEdit(callback, locale.Text("history_cleared", lang), "HTML", nil)
		return
	}
	id, err := strconv.ParseInt(payload, 10, 64)
	if err != nil || id <= 0 {
		return
	}
	item, ok := a.store.historyEntry(a.ctx, userID, id)
	if !ok || item.CacheKey == "" {
		return
	}
	entry, ok := a.store.cachedAudio(a.ctx, item.CacheKey, a.cfg.CacheTTL)
	if !ok {
		a.sendText(chatID, locale.Text("history_expired", lang), "HTML", nil)
		return
	}
	confirmed, err := a.sendCachedAudio(a.ctx, chatID, entry, lang)
	if err != nil {
		if invalidCachedFileError(err) {
			a.store.deleteCachedAudio(a.ctx, item.CacheKey)
			a.sendText(chatID, locale.Text("history_expired", lang), "HTML", nil)
			return
		}
		a.reportError(errorReport{Stage: "history_send", ChatID: chatID, UserID: userID, Format: entry.Format, Error: err.Error()})
		a.sendText(chatID, locale.Text("download_error", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
		return
	}
	receipt := a.receiptFor(userID)
	if receipt != nil {
		receipt.Pending = pendingURL{UserID: userID, ChatID: chatID}
	}
	a.confirmMedia(receipt, confirmed, true, 1)
	a.store.increment(a.ctx, "cache_hits")
}

func (a *app) showInfoMenu(message *tgbotapi.Message, lang string) {
	switch message.Command() {
	case "help":
		a.sendText(message.Chat.ID, a.guideText("help", lang), "HTML", helpKeyboard(lang))
	case "settings":
		a.sendText(message.Chat.ID, a.settingsText(message.From.ID, lang), "HTML", settingsKeyboard(lang))
	}
}

func (a *app) settingsText(userID int64, lang string) string {
	format, quality, _ := a.getPreference(userID)
	return locale.Text("settings_title", lang) + "\n" + locale.Text("settings_current", lang, "value", preferenceLabel(format, quality, lang))
}

// appliedPreferenceHint returns a status line when the download option matches the user's default.
func (a *app) appliedPreferenceHint(userID int64, format, quality, lang string) string {
	if prefFormat, prefQuality, ok := a.getPreference(userID); ok && prefFormat == format && prefQuality == quality {
		return locale.Text("settings_applied_hint", lang, "value", preferenceLabel(format, quality, lang)) + "\n"
	}
	return ""
}

func (a *app) handleDeliveryChoice(callback *tgbotapi.CallbackQuery) {
	parts := strings.SplitN(callback.Data, ":", 5)
	if len(parts) != 5 || (parts[1] != "zip" && parts[1] != "individual") || !validDownloadOption(parts[2], parts[3]) {
		return
	}
	chatID := callback.From.ID
	if callback.Message != nil && callback.Message.Chat != nil {
		chatID = callback.Message.Chat.ID
	}
	if _, ok := a.setURLDelivery(parts[4], callback.From.ID, chatID, parts[1]); !ok {
		a.sendText(callback.From.ID, locale.Text("action_unavailable", a.langOrDefault(callback.From.ID)), "", nil)
		return
	}
	callback.Data = "dl:" + parts[2] + ":" + parts[3] + ":" + parts[4]
	a.handleDownload(callback)
}

func (a *app) runDownloadRangeQueuedWithPreview(ctx context.Context, url, format, quality string, start, end int, preview mediaPreview, queued func(int), progress downloadProgress) ([]downloadResult, error) {
	if id := singleYouTubeID(url); start == 0 && end == 0 && !preview.IsPlaylist && id != "" {
		// Search, inline and recognition already identified the video. Keep
		// their metadata and let the download's match filter check the stream.
		if a.cfg.YouTubeSingleExtract && validDownloadOption(format, quality) &&
			preview.probe == nil && preview.TrackCount == 1 && preview.Extractor == "youtube" &&
			preview.SourceID == id && singleYouTubeID(preview.URL) == id {
			preview.direct = true
		}
		return a.prepareSource(ctx, pendingURL{URL: url, Preview: preview}, format, quality, func(ctx context.Context) ([]downloadResult, error) {
			return a.downloadRangeInSlot(ctx, url, format, quality, start, end, preview, queued, progress)
		})
	}
	return a.downloadRangeInSlot(ctx, url, format, quality, start, end, preview, queued, progress)
}

func (a *app) downloadRangeInSlot(ctx context.Context, url, format, quality string, start, end int, preview mediaPreview, queued func(int), progress downloadProgress) ([]downloadResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if start == 0 && end == 0 {
		if result, oversized := a.downloader.oversizedPreview(pendingURL{URL: url, Preview: preview}, format, quality); oversized {
			return []downloadResult{result}, nil
		}
	}
	started := time.Now()
	_, release, err := a.downloads.AcquireNotify(ctx, queued)
	logMediaStageContext(ctx, "download_queue", sourceHost(url), started, 0, err == nil, "format", format, "quality", quality)
	if err != nil {
		if errors.Is(err, queue.ErrFull) && a.store != nil {
			a.store.increment(a.ctx, "queue_rejected")
		}
		return nil, err
	}
	defer release()
	return a.downloader.downloadRangeWithPreview(withDiskBudget(ctx, a.disk), url, format, quality, start, end, preview, progress)
}

func (a *app) cancelActiveDownload(callback *tgbotapi.CallbackQuery) bool {
	key := strings.TrimPrefix(callback.Data, "cancel_download:")
	chatID := callback.From.ID
	if callback.Message != nil && callback.Message.Chat != nil {
		chatID = callback.Message.Chat.ID
	}
	download, ok := a.getActiveDownload(key, callback.From.ID, chatID)
	if ok {
		download.cancel()
	}
	return ok
}

func (a *app) answerCallback(ctx context.Context, callback *tgbotapi.CallbackQuery, text string) {
	if _, err := telegram.RequestContext(ctx, a.bot, tgbotapi.NewCallback(callback.ID, text)); err != nil && ctx.Err() == nil {
		log.Printf("Не удалось ответить на callback: %v", err)
	}
}

func (a *app) showCancelledDownload(chatID int64, status *tgbotapi.Message, lang string, confirmed int) {
	ctx, cancel := context.WithTimeout(a.ctx, cancelFeedbackTimeout)
	defer cancel()
	text := locale.Text("download_cancelled", lang, "sent", strconv.Itoa(confirmed))
	if status != nil && status.Chat != nil {
		edit := tgbotapi.NewEditMessageTextAndMarkup(status.Chat.ID, status.MessageID, text, *emptyInlineKeyboard())
		if _, err := telegram.SendContext(ctx, a.bot, edit); err == nil || !statusMessageGone(err) {
			return
		}
	}
	a.sendTextContext(ctx, chatID, text, "", nil)
}

func (a *app) handlePendingCancel(callback *tgbotapi.CallbackQuery) {
	chatID := callback.From.ID
	if callback.Message != nil && callback.Message.Chat != nil {
		chatID = callback.Message.Chat.ID
	}
	lang := a.langOrDefault(callback.From.ID)
	key := strings.TrimPrefix(callback.Data, "cancel:")
	if _, ok := a.popURL(key, callback.From.ID, chatID); !ok {
		a.sendText(callback.From.ID, locale.Text("action_unavailable", lang), "", nil)
		return
	}
	a.safeEdit(callback, locale.Text("cancelled", lang), "", nil)
}

func (a *app) sendResultsIndividually(chatID int64, results []downloadResult, format, lang string, reporters ...*statusReporter) (deliveryReport, error) {
	return a.sendResultsIndividuallyWithSummary(chatID, results, format, lang, true, reporters...)
}

func (a *app) sendResultsIndividuallyWithSummary(chatID int64, results []downloadResult, format, lang string, showSummary bool, reporters ...*statusReporter) (deliveryReport, error) {
	for _, result := range results {
		if result.Cached != nil {
			return a.sendCachedResults(chatID, results, format, lang, showSummary, reporters...)
		}
	}
	var reporter *statusReporter
	if len(reporters) > 0 {
		reporter = reporters[0]
	}
	ctx := reporterContext(reporter)
	defer a.downloader.clearSessions(results)
	failures := deliveryFailures{total: len(results)}
	defer func() { a.reportDeliveryFailures("send", chatID, format, failures) }()

	type batchAudio struct {
		index  int
		result downloadResult
		size   int64
	}
	items := make([]batchAudio, 0, len(results))
	report := deliveryReport{Failed: len(results)}
	for i, result := range results {
		if ctx.Err() != nil {
			report.Interrupted = true
			return report, nil
		}
		if result.Position == 0 {
			result.Position = i + 1
		}
		if receiptFrom(ctx).sent(result.Position) {
			report.Delivered++
			report.Failed--
			continue
		}
		idx, total := strconv.Itoa(i+1), strconv.Itoa(len(results))
		if result.diskFull {
			continue
		}
		if result.TooLarge {
			report.TooLarge = append(report.TooLarge, result)
			continue
		}
		if result.Error != "" {
			failures.addSource(i+1, result.Error)
			a.sendText(chatID, locale.Text("send_error", lang, "idx", idx, "total", total, "error", html.EscapeString(localizedMediaError(result.Error, lang))), "HTML", nil)
			continue
		}
		info, err := os.Stat(result.FilePath)
		if err != nil || !info.Mode().IsRegular() {
			failures.add(i+1, "file not found: "+filepath.Base(result.FilePath))
			a.sendText(chatID, locale.Text("file_not_found", lang, "idx", idx, "total", total, "name", filepath.Base(result.FilePath)), "", nil)
			continue
		}
		if info.Size() > a.fileLimit() {
			result.TooLarge, result.Size = true, info.Size()
			report.TooLarge = append(report.TooLarge, result)
			continue
		}
		items = append(items, batchAudio{index: i, result: result, size: info.Size()})
	}
	if !telegramAudioFormat(format) {
		for _, item := range items {
			progress := newUploadBatchProgress(ctx, reporter, item.size)
			document := tgbotapi.NewDocument(chatID, uploadFileForResult(item.result, progress))
			document.Caption = buildCaption(item.result, item.size, format, lang, item.index+1, len(results))
			document.ParseMode = "HTML"
			uploadStarted := time.Now()
			message, err := telegram.SendContext(progress.ctx, a.bot, document)
			progress.cancel()
			logMediaStageContext(reporterContext(reporter), "telegram_upload", "telegram", uploadStarted, item.size, err == nil, "mode", "multipart", "format", format)
			if err != nil {
				if ctx.Err() != nil {
					report.Interrupted = true
					break
				}
				failures.add(item.index+1, err.Error())
				a.sendText(chatID, locale.Text("send_failed", lang, "idx", strconv.Itoa(item.index+1), "total", strconv.Itoa(len(results)), "error", html.EscapeString(err.Error())), "HTML", nil)
				continue
			}
			a.confirmMedia(receiptFrom(ctx), confirmedDocument(message), false, item.result.Position)
			a.cacheDeliveredAudio(item.result, format, item.size, message)
			mediaOperationFromContext(reporterContext(reporter)).delivered(reporterContext(reporter))
			report.Delivered++
			report.Failed--
		}
		if showSummary && !report.Interrupted {
			a.sendPlaylistSummary(chatID, report, lang)
		}
		return report, nil
	}
	sizes := make([]int64, len(items))
	for i, item := range items {
		sizes[i] = item.size
	}
groups:
	for start := 0; start < len(items); {
		end := mediaGroupEnd(sizes, start)
		batch := items[start:end]
		start = end
		var batchSize int64
		for _, item := range batch {
			batchSize += item.size
		}
		progress := newUploadBatchProgress(ctx, reporter, batchSize)
		media := make([]interface{}, 0, len(batch))
		for _, item := range batch {
			input := tgbotapi.NewInputMediaAudio(uploadFileForResult(item.result, progress))
			input.Caption = buildCaption(item.result, item.size, format, lang, item.index+1, len(results))
			input.ParseMode = "HTML"
			input.Title = firstNonEmpty(displayTrackTitle(item.result.Artist, item.result.Title), strings.TrimSuffix(filepath.Base(item.result.FilePath), filepath.Ext(item.result.FilePath)))
			input.Performer = item.result.Artist
			input.Duration = inlineDurationSeconds(item.result.Duration)
			media = append(media, input)
		}
		var delivered []tgbotapi.Message
		var sendErr error
		uploadStarted := time.Now()
		if len(batch) == 1 {
			audio := tgbotapi.NewAudio(chatID, uploadFileForResult(batch[0].result, progress))
			audio.Caption, audio.ParseMode = buildCaption(batch[0].result, batch[0].size, format, lang, batch[0].index+1, len(results)), "HTML"
			audio.Title, audio.Performer = displayTrackTitle(batch[0].result.Artist, batch[0].result.Title), batch[0].result.Artist
			message, err := telegram.SendContext(progress.ctx, a.bot, audio)
			sendErr = err
			delivered = []tgbotapi.Message{message}
		} else {
			delivered, sendErr = telegram.SendMediaGroupContext(progress.ctx, a.bot, tgbotapi.NewMediaGroup(chatID, media))
		}
		progress.cancel()
		logMediaStageContext(reporterContext(reporter), "telegram_upload", "telegram", uploadStarted, batchSize, sendErr == nil, "mode", "multipart", "format", format)
		if sendErr == nil {
			var confirmed []confirmedPosition
			seen := make(map[int]bool)
			for i := range min(len(delivered), len(batch)) {
				m := delivered[i]
				measured := confirmedAudio(m) && !seen[m.MessageID]
				seen[m.MessageID] = true
				confirmed = append(confirmed, confirmedPosition{batch[i].result.Position, measured})
			}
			a.confirmPositions(receiptFrom(ctx), confirmed, false)
			mediaOperationFromContext(reporterContext(reporter)).delivered(reporterContext(reporter))
		}
		if sendErr != nil {
			if ctx.Err() != nil {
				report.Interrupted = true
				break
			}
			log.Printf("Не удалось отправить группу аудио: %v", sendErr)
			if len(batch) == 1 || !telegram.CanFallbackToIndividual(sendErr) {
				for _, item := range batch {
					failures.add(item.index+1, sendErr.Error())
					a.sendText(chatID, locale.Text("send_failed", lang, "idx", strconv.Itoa(item.index+1), "total", strconv.Itoa(len(results)), "error", html.EscapeString(sendErr.Error())), "HTML", nil)
				}
				continue
			}
			for _, item := range batch {
				fallbackProgress := newUploadBatchProgress(ctx, reporter, item.size)
				audio := tgbotapi.NewAudio(chatID, uploadFileForResult(item.result, fallbackProgress))
				audio.Title, audio.Performer = displayTrackTitle(item.result.Artist, item.result.Title), item.result.Artist
				audio.Caption, audio.ParseMode = buildCaption(item.result, item.size, format, lang, item.index+1, len(results)), "HTML"
				fallbackStarted := time.Now()
				message, err := telegram.SendContext(fallbackProgress.ctx, a.bot, audio)
				fallbackProgress.cancel()
				logMediaStageContext(reporterContext(reporter), "telegram_upload", "telegram", fallbackStarted, item.size, err == nil, "mode", "multipart_fallback", "format", format)
				if err != nil {
					if ctx.Err() != nil {
						report.Interrupted = true
						break groups
					}
					failures.add(item.index+1, err.Error())
					a.sendText(chatID, locale.Text("send_failed", lang, "idx", strconv.Itoa(item.index+1), "total", strconv.Itoa(len(results)), "error", html.EscapeString(err.Error())), "HTML", nil)
					continue
				}
				a.confirmMedia(receiptFrom(ctx), confirmedAudio(message), false, item.result.Position)
				a.cacheDeliveredAudio(item.result, format, item.size, message)
				mediaOperationFromContext(reporterContext(reporter)).delivered(reporterContext(reporter))
				report.Delivered++
				report.Failed--
			}
			continue
		}
		for i, message := range delivered {
			if i < len(batch) {
				a.cacheDeliveredAudio(batch[i].result, format, batch[i].size, message)
				report.Delivered++
				report.Failed--
			}
		}
	}
	if showSummary && !report.Interrupted {
		a.sendPlaylistSummary(chatID, report, lang)
	}
	return report, nil
}

func (a *app) cacheDeliveredAudio(result downloadResult, format string, size int64, delivered tgbotapi.Message) {
	if a.store == nil || result.CacheKey == "" {
		return
	}
	entry := cachedAudio{Key: result.CacheKey, Title: result.Title, Artist: result.Artist, Duration: result.Duration, Format: format, Quality: result.Quality, Size: size, Source: sourceHost(result.URL)}
	if delivered.Audio != nil {
		entry.FileID, entry.MediaType = delivered.Audio.FileID, "audio"
	} else if delivered.Document != nil {
		entry.FileID, entry.MediaType = delivered.Document.FileID, "document"
	}
	if entry.FileID != "" {
		_ = a.store.putCachedAudio(a.ctx, entry)
	}
}

// playlistPart is one batch of a playlist delivered in batches: its first and last track and
// the last track of the whole selection.
type playlistPart struct {
	start, end, last int
}

// errDeliveryReported stops a batched delivery after an error the user has already been told about.
var errDeliveryReported = errors.New("delivery stopped")

// sendZIPArchives packs the downloaded results into archives under the upload limit and sends
// them. The archives of a playlist part are named after its tracks, and the progress and summary
// messages are then left to the caller. Disk stops are also reported by the caller.
func (a *app) sendZIPArchives(ctx context.Context, chatID int64, results []downloadResult, format, lang string, part *playlistPart, reporters ...*statusReporter) (deliveryReport, error) {
	var reporter *statusReporter
	if len(reporters) > 0 {
		reporter = reporters[0]
	}
	ctx = withDiskBudget(ctx, a.disk)
	defer a.downloader.clearSessions(results)
	if err := ctx.Err(); err != nil {
		return deliveryReport{}, err
	}

	failures := deliveryFailures{total: len(results)}
	defer func() { a.reportDeliveryFailures("zip", chatID, format, failures) }()
	valid := make([]downloadResult, 0, len(results))
	var tooLarge []downloadResult
	var diskStopped bool
	var alreadySent int
	for i, result := range results {
		if result.Position == 0 {
			result.Position = i + 1
		}
		if receiptFrom(ctx).sent(result.Position) {
			alreadySent++
			continue
		}
		switch {
		case result.diskFull:
			diskStopped = true
		case result.TooLarge:
			tooLarge = append(tooLarge, result)
		case result.Error != "":
			failures.addSource(i+1, result.Error)
		case regularFileExists(result.FilePath):
			// A file over the limit would make its archive part too large as well.
			if size := regularFileSize(result.FilePath); size > a.fileLimit() {
				result.TooLarge, result.Size = true, size
				tooLarge = append(tooLarge, result)
				continue
			}
			valid = append(valid, result)
		}
	}
	if len(valid) == 0 && alreadySent > 0 {
		return deliveryReport{Delivered: alreadySent, Failed: len(results) - alreadySent, TooLarge: tooLarge}, nil
	}
	if len(valid) == 0 {
		if len(tooLarge) == 0 && !diskStopped && part == nil {
			a.sendText(chatID, locale.Text("no_files_for_zip", lang), "", nil)
		}
		return deliveryReport{Failed: len(results), TooLarge: tooLarge}, nil
	}
	if part == nil {
		a.sendText(chatID, locale.Text("zipping", lang, "count", strconv.Itoa(len(valid))), "", nil)
	}
	// Each archive consumes its inputs. Keep another link for repeated
	// sources, including repeats assigned to a later archive part.
	defer func() { a.downloader.clearSessions(valid) }()
	seenPaths := make(map[string]bool)
	for i, result := range valid {
		if !seenPaths[result.FilePath] {
			seenPaths[result.FilePath] = true
			continue
		}
		copies, err := a.downloader.cloneResults([]downloadResult{result})
		if errors.Is(err, errDiskFull) {
			return deliveryReport{Failed: len(results), TooLarge: tooLarge}, err
		}
		if err != nil {
			a.reportError(errorReport{Stage: "zip", ChatID: chatID, Format: format, Error: err.Error()})
			a.sendText(chatID, locale.Text("zip_error", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
			return deliveryReport{Failed: len(results), TooLarge: tooLarge}, fmt.Errorf("%w: %v", errDeliveryReported, err)
		}
		valid[i] = copies[0]
	}
	chunks := splitResultsBySize(valid, a.fileLimit()*9/10)
	var archive albumZIPDocument
	delivered := alreadySent
	skipped := len(results) - len(valid) - alreadySent
	skippedLine := ""
	if skipped > 0 {
		skippedLine = locale.Text("zip_caption_skipped", lang, "skipped", strconv.Itoa(skipped))
	}
	for index, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return deliveryReport{Delivered: delivered, Failed: len(results) - delivered, TooLarge: tooLarge}, err
		}
		zipID, err := randomID()
		if err != nil {
			a.reportError(errorReport{Stage: "zip", ChatID: chatID, Format: format, Error: err.Error()})
			a.sendText(chatID, locale.Text("zip_error", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
			return deliveryReport{Delivered: delivered, Failed: len(results) - delivered, TooLarge: tooLarge}, fmt.Errorf("%w: %v", errDeliveryReported, err)
		}
		// Do not write into a source session that might belong to a different flight.
		zipDir := filepath.Join(a.downloader.downloadDir, zipID)
		zipPath := filepath.Join(zipDir, zipName(part, index, len(chunks), zipID))
		var largest int64
		for i := range chunk {
			chunk[i].Size = regularFileSize(chunk[i].FilePath)
			largest = max(largest, chunk[i].Size)
		}
		err = os.Mkdir(zipDir, 0o700)
		if err == nil {
			work, finish, admitErr := monitorDiskWrite(ctx, zipDir, largest+4096)
			err = admitErr
			lease := diskScopeFrom(work).lease
			defer func() {
				a.downloader.clearSession(zipID)
				lease.reconcile()
			}()
			if err == nil {
				packStarted := time.Now()
				err = createZIPContext(work, zipPath, chunk, true)
				logMediaStageContext(ctx, "zip_pack", "local", packStarted, 0, err == nil, "mode", "zip")
				err = firstError(checkpointDiskWrite(work), err)
				if err != nil {
					resumeDiskWrite(work)
					a.downloader.clearSession(zipID)
				}
				_ = finish()
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return deliveryReport{Delivered: delivered, Failed: len(results) - delivered, TooLarge: tooLarge}, ctx.Err()
			}
			if errors.Is(err, errDiskFull) || diskSpaceError(err) {
				return deliveryReport{Delivered: delivered, Failed: len(results) - delivered, TooLarge: tooLarge}, errDiskFull
			}
			a.reportError(errorReport{Stage: "zip", ChatID: chatID, Format: format, Error: err.Error()})
			a.sendText(chatID, locale.Text("zip_error", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
			return deliveryReport{Delivered: delivered, Failed: len(results) - delivered, TooLarge: tooLarge}, fmt.Errorf("%w: %v", errDeliveryReported, err)
		}
		if index == len(chunks)-1 {
			// The final archive is read-only from here, but still occupies space.
			diskScopeFrom(ctx).lease.release()
		}
		info, err := os.Stat(zipPath)
		if err != nil {
			a.reportError(errorReport{Stage: "zip", ChatID: chatID, Format: format, Error: err.Error()})
			a.sendText(chatID, locale.Text("zip_error", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
			return deliveryReport{Delivered: delivered, Failed: len(results) - delivered, TooLarge: tooLarge}, fmt.Errorf("%w: %v", errDeliveryReported, err)
		}
		if info.Size() > a.fileLimit() {
			// Only a part of one file just under the limit can outgrow it with the archive
			// overhead; its tracks are offered in a lighter format and the other parts still go.
			_ = os.Remove(zipPath)
			for _, result := range chunk {
				result.TooLarge = true
				tooLarge = append(tooLarge, result)
			}
			continue
		}
		progress := newUploadBatchProgress(ctx, reporter, info.Size())
		document := tgbotapi.NewDocument(chatID, progressFile{path: zipPath, progress: progress})
		partLine := ""
		switch {
		case part != nil && len(chunks) > 1:
			partLine = locale.Text("zip_tracks_part", lang, "start", strconv.Itoa(part.start), "end", strconv.Itoa(part.end), "part", strconv.Itoa(index+1), "total", strconv.Itoa(len(chunks)))
		case part != nil:
			partLine = locale.Text("zip_tracks", lang, "start", strconv.Itoa(part.start), "end", strconv.Itoa(part.end))
		case len(chunks) > 1:
			partLine = locale.Text("zip_part", lang, "part", strconv.Itoa(index+1), "total", strconv.Itoa(len(chunks)))
		}
		document.Caption = locale.Text("zip_caption", lang, "count", strconv.Itoa(len(chunk)), "size", humanSize(info.Size(), lang), "fmt", strings.ToUpper(format), "skipped", skippedLine+partLine)
		document.ParseMode = "HTML"
		uploadStarted := time.Now()
		message, err := telegram.SendContext(progress.ctx, a.bot, document)
		progress.cancel()
		logMediaStageContext(ctx, "telegram_upload", "telegram", uploadStarted, info.Size(), err == nil, "mode", "zip", "format", format)
		_ = os.Remove(zipPath)
		if err != nil {
			if ctx.Err() != nil {
				return deliveryReport{Delivered: delivered, Failed: len(results) - delivered, TooLarge: tooLarge}, ctx.Err()
			}
			a.reportError(errorReport{Stage: "zip", ChatID: chatID, Format: format, Error: err.Error()})
			a.sendText(chatID, locale.Text("zip_error", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
			return deliveryReport{Delivered: delivered, Failed: len(results) - delivered, TooLarge: tooLarge}, fmt.Errorf("%w: %v", errDeliveryReported, err)
		}
		if a.cfg.AlbumZIPCache && part == nil && len(chunk) == len(results) && confirmedDocument(message) &&
			(message.Document.FileSize == 0 || int64(message.Document.FileSize) == info.Size()) {
			archive = albumZIPDocument{id: message.Document.FileID, size: info.Size()}
		}
		var positions []confirmedPosition
		for _, track := range chunk {
			audio := audioExtensions[strings.ToLower(filepath.Ext(track.FilePath))]
			positions = append(positions, confirmedPosition{track.Position, audio && confirmedDocument(message)})
		}
		a.confirmPositions(receiptFrom(ctx), positions, false)
		delivered += len(chunk)
		mediaOperationFromContext(ctx).delivered(ctx)
	}
	if delivered > 0 && part == nil {
		a.sendText(chatID, locale.Text("zip_sent", lang), "", nil)
	}
	return deliveryReport{Delivered: delivered, Failed: len(results) - delivered, TooLarge: tooLarge, archive: archive}, nil
}

// zipName names archive index of total; the archives of a playlist part carry its tracks, padded
// to the width of the last track so that they sort in order.
func zipName(part *playlistPart, index, total int, id string) string {
	name := fmt.Sprintf("playlist_%02d_of_%02d", index+1, total)
	if part != nil {
		width := len(strconv.Itoa(part.last))
		name = fmt.Sprintf("playlist_%0*d-%0*d", width, part.start, width, part.end)
		if total > 1 {
			name += fmt.Sprintf("_%02d_of_%02d", index+1, total)
		}
	}
	return name + "_" + id + ".zip"
}

func splitResultsBySize(results []downloadResult, limit int64) [][]downloadResult {
	var chunks [][]downloadResult
	var current []downloadResult
	var size int64
	for _, result := range results {
		info, err := os.Stat(result.FilePath)
		if err != nil {
			continue
		}
		if len(current) > 0 && size+info.Size() > limit {
			chunks = append(chunks, current)
			current = nil
			size = 0
		}
		current = append(current, result)
		size += info.Size()
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks
}

// mediaGroupEnd returns where the media group starting at start ends: a group holds up to 10
// tracks and, behind a local Bot API server with its larger files, no more than mediaGroupMaxBytes
// unless a single track is larger, so one request stays bounded.
func mediaGroupEnd(sizes []int64, start int) int {
	end := start
	var total int64
	for end < len(sizes) && end-start < 10 && (end == start || total+sizes[end] <= mediaGroupMaxBytes) {
		total += sizes[end]
		end++
	}
	return end
}

// fileLimit is the upload limit: MAX_FILE_SIZE, capped by what the Bot API server accepts.
func (a *app) fileLimit() int64 {
	limit := maxFileSize
	if a.cfg.TelegramAPIURL != "" {
		limit = localMaxFileSize
	}
	if a.cfg.MaxFileSize > 0 && a.cfg.MaxFileSize <= limit {
		return a.cfg.MaxFileSize
	}
	return maxFileSize
}

func (a *app) guideText(key, lang string) string {
	username := "bot_username"
	if a.bot != nil && a.bot.Self.UserName != "" {
		username = a.bot.Self.UserName
	}
	return locale.Text(key, lang, "username", html.EscapeString(username))
}

// helpSectionText renders one help section by folding the guide paragraphs into a single message.
func (a *app) helpSectionText(section, lang string) (string, bool) {
	switch section {
	case "search":
		return a.guideText("help_search", lang) + "\n\n" + locale.Text("recognition_help", lang) + "\n\n" + a.guideText("help_inline", lang), true
	case "links":
		return locale.Text("help_links", lang) + "\n\n" + locale.Text("help_services", lang), true
	case "collections":
		text := locale.Text("help_collections", lang) + "\n\n" + locale.Text("help_export", lang)
		if a.cfg.LastfmAPIKey != "" {
			text += "\n\n" + locale.Text("lastfm_help", lang)
		}
		return text, true
	case "formats":
		return locale.Text("help_formats", lang) + "\n\n" + locale.Text("help_commands", lang) + "\n" + locale.Text("notify_help", lang) + "\n" + locale.Text("id_help", lang), true
	}
	return "", false
}

// handleHelpSection swaps the help message between the table of contents and section texts.
func (a *app) handleHelpSection(callback *tgbotapi.CallbackQuery) {
	section := strings.TrimPrefix(callback.Data, "help:")
	lang := a.langOrDefault(callback.From.ID)
	if section == "main" {
		a.safeEdit(callback, a.guideText("help", lang), "HTML", helpKeyboard(lang))
		return
	}
	text, ok := a.helpSectionText(section, lang)
	if !ok {
		return
	}
	a.safeEdit(callback, text, "HTML", helpBackKeyboard(lang))
}

func (a *app) sendText(chatID int64, text, parseMode string, markup *tgbotapi.InlineKeyboardMarkup) *tgbotapi.Message {
	return a.sendTextContext(context.Background(), chatID, text, parseMode, markup)
}

func (a *app) sendTextContext(ctx context.Context, chatID int64, text, parseMode string, markup *tgbotapi.InlineKeyboardMarkup) *tgbotapi.Message {
	message := tgbotapi.NewMessage(chatID, text)
	message.ParseMode = parseMode
	if markup != nil {
		message.ReplyMarkup = *markup
	}
	sent, err := telegram.SendContext(ctx, a.bot, message)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("Не удалось отправить сообщение в чат %d: %v", chatID, err)
		}
		return nil
	}
	return &sent
}

func (a *app) safeEdit(callback *tgbotapi.CallbackQuery, text, parseMode string, markup *tgbotapi.InlineKeyboardMarkup) *tgbotapi.Message {
	if callback.Message != nil && callback.Message.Chat != nil {
		config := tgbotapi.NewEditMessageText(callback.Message.Chat.ID, callback.Message.MessageID, text)
		config.ParseMode = parseMode
		config.ReplyMarkup = markup
		message, err := telegram.Send(a.bot, config)
		if err == nil {
			return &message
		}
		log.Printf("Не удалось изменить сообщение: %v", err)
	}
	return a.sendText(callback.From.ID, text, parseMode, markup)
}
