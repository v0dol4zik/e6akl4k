package main

import (
	"context"
	"errors"
	"html"
	"log"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
	"musicbot/src/internal/telegram"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// errInlineCollection marks a playlist, album or channel link: inline mode sends one track, so
// such links are left to the bot chat.
var errInlineCollection = errors.New("inline-режим не скачивает плейлисты")

// inlineArticle is an InlineQueryResultArticle with the field names of the current Bot API: the
// vendored library still sends thumb_url, which Bot API 6.6 renamed to thumbnail_url.
type inlineArticle struct {
	Type                string                           `json:"type"`
	ID                  string                           `json:"id"`
	Title               string                           `json:"title"`
	Description         string                           `json:"description,omitempty"`
	ThumbnailURL        string                           `json:"thumbnail_url,omitempty"`
	InputMessageContent tgbotapi.InputTextMessageContent `json:"input_message_content"`
	ReplyMarkup         *tgbotapi.InlineKeyboardMarkup   `json:"reply_markup,omitempty"`
}

func (a *app) handleInlineQuery(query *tgbotapi.InlineQuery) {
	a.handleInlineQueryAt(query, updateTiming{})
}
func (a *app) handleInlineQueryAt(query *tgbotapi.InlineQuery, timing updateTiming) {
	if query == nil || query.From == nil {
		return
	}
	lang := a.inlineLang(query.From)
	if a.inline == nil {
		a.answerInline(query.ID, nil, locale.Text("inline_switch_pm", lang))
		return
	}
	text := strings.TrimSpace(query.Query)
	if text == "" {
		a.inline.cancelQuery(query.From.ID)
		a.answerInline(query.ID, nil, locale.Text("inline_hint_empty", lang))
		return
	}

	ctx, queryID := a.inline.beginQuery(a.ctx, query.From.ID)
	defer a.inline.finishQuery(query.From.ID, queryID)
	directURL := detectURL(text)
	if directURL == "" {
		if utf8.RuneCountInString(text) < inlineMinQueryLen {
			a.answerInline(query.ID, nil, locale.Text("inline_hint_short", lang))
			return
		}
		// A query arrives on every keystroke: the next one cancels this wait.
		timer := time.NewTimer(inlineDebounce)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return
		}
	}
	if allowed, _ := a.inlineLimiter.Allow(query.From.ID); !allowed {
		if a.store != nil {
			a.store.increment(a.ctx, "rate_limited")
		}
		a.answerInline(query.ID, nil, locale.Text("inline_hint_limited", lang))
		return
	}
	op := timing.begin("inline", "inline")
	ctx = withMediaOperation(ctx, op)
	candidates, hint := a.inlineLookup(ctx, text, directURL)
	if errors.Is(ctx.Err(), context.Canceled) {
		// A newer query replaced this one, and Telegram no longer shows its answer.
		return
	}

	ids := make([]string, 0, len(candidates))
	results := make([]interface{}, 0, len(candidates))
	for _, candidate := range candidates {
		candidate.operation = op
		candidate.UserID = query.From.ID
		fileID := a.inline.cachedFileID(candidate.CacheKey)
		candidate.readyAudio = fileID != ""
		resultID, err := a.inline.storeCandidate(candidate)
		if err != nil {
			log.Printf("Сохранить inline-результат: %v", err)
			continue
		}
		ids = append(ids, resultID)
		results = append(results, inlineResult(resultID, candidate, fileID, lang))
	}
	shown := a.answerInline(query.ID, results, locale.Text(hint, lang))
	if shown && len(ids) > 0 {
		ready := op.branch()
		ready.readyAt = time.Now()
		a.inline.mu.Lock()
		for _, id := range ids {
			if c, ok := a.inline.candidates[id]; ok {
				c.operation = ready
				a.inline.candidates[id] = c
			}
		}
		a.inline.mu.Unlock()
	}
	logMediaStageContext(ctx, "search_results", "telegram", op.started, 0, shown && len(ids) > 0)
}

// inlineLookup finds the results of an inline query. hint is the locale key of the button above
// them, which also explains an empty list: a playlist link, nothing found, a failed search.
func (a *app) inlineLookup(ctx context.Context, text, directURL string) ([]inlineCandidate, string) {
	var candidates []inlineCandidate
	var err error
	if directURL != "" {
		candidates, err = a.lookupInlineURL(ctx, directURL)
	} else {
		candidates, err = a.runRankedLookup(ctx, text, 0)
	}
	switch {
	case errors.Is(err, queue.ErrFull):
		return nil, "inline_hint_busy"
	case err == nil && len(candidates) > 0:
		return candidates, "inline_switch_pm"
	case err == nil || errors.Is(err, errNothingFound):
		return nil, "inline_hint_nothing"
	case errors.Is(err, errInlineCollection):
		return nil, "inline_hint_playlist"
	case errors.Is(err, errMusicServiceBlocked):
		return nil, "inline_hint_blocked"
	case errors.Is(err, errGenericLinkPage):
		return nil, "inline_hint_link"
	}
	if !errors.Is(err, context.Canceled) {
		if vkVideoID(directURL) != "" {
			text = safeTraceURL(directURL)
		}
		log.Printf("Inline-поиск %q: %v", text, err)
	}
	return nil, "inline_hint_error"
}

// Direct links still need a lookup slot. Release it before a metadata-only
// service starts a separate YouTube search, even with just one worker.
func (a *app) lookupInlineURL(ctx context.Context, rawURL string) ([]inlineCandidate, error) {
	queued := time.Now()
	_, release, err := a.lookups.Acquire(ctx)
	logMediaStageContext(ctx, "lookup_queue", "inline", queued, 0, err == nil)
	if err != nil {
		if errors.Is(err, queue.ErrFull) && a.store != nil {
			a.store.increment(a.ctx, "queue_rejected")
		}
		return nil, err
	}
	if !requiresMusicResolution(rawURL) {
		defer release()
		return a.inlineLinkCandidates(ctx, rawURL)
	}
	rawURL = expandMusicShortLink(ctx, rawURL)
	if musicCollectionKind(rawURL) != "" {
		release()
		return nil, errInlineCollection
	}
	preview, err := a.inspectURL(ctx, rawURL)
	release()
	if err != nil {
		return nil, err
	}
	return a.runRankedLookup(ctx, musicSearchQuery(preview), preview.DurationSeconds)
}

// A YouTube video is named through oEmbed: a full yt-dlp probe takes most
// of the time an inline answer may wait.
func (a *app) inlineLinkCandidates(ctx context.Context, rawURL string) ([]inlineCandidate, error) {
	id, playlist := youtubeLinkTarget(rawURL)
	if playlist {
		return nil, errInlineCollection
	}
	if id != "" {
		candidate := youtubeCandidate(id)
		title, author, err := fetchOEmbed(ctx, "https://www.youtube.com/oembed?format=json&url="+url.QueryEscape(candidate.URL))
		if err == nil {
			candidate.Title, candidate.Artist = title, author
			return []inlineCandidate{candidate}, nil
		}
		// An age-restricted or embed-disabled video has no oEmbed; the probe may still read it.
		rawURL = candidate.URL
	}
	vkID := vkVideoID(rawURL)
	if vkID != "" {
		ctx = context.WithValue(ctx, vkVideoGuestOnlyKey{}, true)
	}
	preview, err := a.downloader.preview(ctx, rawURL)
	if vkID != "" && errors.Is(err, vkVideoLogin) {
		// Leave CacheKey empty: neither query nor chosen-result handling may
		// deliver a previous file_id until VK confirms the current permissions.
		return []inlineCandidate{{URL: rawURL, Title: "VK · " + vkID, deferredVK: true}}, nil
	}
	if err != nil {
		return nil, err
	}
	if preview.IsPlaylist {
		return nil, errInlineCollection
	}
	thumbnail := youtubeThumbnail(id)
	if thumbnail == "" && strings.HasPrefix(preview.Thumbnail, "https://") {
		thumbnail = preview.Thumbnail
	}
	return []inlineCandidate{{
		URL: rawURL, CacheKey: inlineCacheKey(rawURL, preview.Extractor, preview.SourceID),
		Title: preview.Title, Artist: preview.Artist, Duration: preview.Duration,
		SourceID: preview.SourceID, Extractor: preview.Extractor, Thumbnail: thumbnail,
	}}, nil
}

// inlineAudioCaption mirrors the HTML caption format of direct sends: bold title,
// artist, duration and the source the audio file was originally fetched from.
func inlineAudioCaption(candidate inlineCandidate) string {
	var lines []string
	if title := strings.TrimSpace(displayTrackTitle(candidate.Artist, candidate.Title)); title != "" {
		lines = append(lines, "<b>"+html.EscapeString(shortenRunes(title, maxTitleLength))+"</b>")
	}
	if artist := strings.TrimSpace(candidate.Artist); artist != "" {
		lines = append(lines, html.EscapeString(shortenRunes(artist, maxTitleLength)))
	}
	if duration := strings.TrimSpace(candidate.Duration); duration != "" {
		lines = append(lines, html.EscapeString(duration))
	}
	if source := sourceDisplayName(candidate.URL); source != "" {
		lines = append(lines, source)
	}
	return strings.Join(lines, "\n")
}

// inlineResult shows a cached track as ready audio. Any other track is an article: its message
// names the track, and the download turns it into the audio once it is sent.
func inlineResult(resultID string, candidate inlineCandidate, fileID, lang string) interface{} {
	if fileID != "" {
		audio := tgbotapi.NewInlineQueryResultCachedAudio(resultID, fileID)
		if caption := inlineAudioCaption(candidate); caption != "" {
			audio.Caption = caption
			audio.ParseMode = tgbotapi.ModeHTML
		}
		return audio
	}
	markup := tgbotapi.NewInlineKeyboardMarkup(tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData(locale.Text("inline_cancel", lang), "inline_cancel:"+resultID),
	))
	return inlineArticle{
		Type:         "article",
		ID:           resultID,
		Title:        shortenRunes(firstNonEmpty(displayTrackTitle(candidate.Artist, candidate.Title), "Unknown"), maxTitleLength),
		Description:  inlineDetails(candidate),
		ThumbnailURL: candidate.Thumbnail,
		InputMessageContent: tgbotapi.InputTextMessageContent{
			Text:      inlineMessageText(locale.Text("inline_loading", lang), candidate),
			ParseMode: "HTML",
		},
		ReplyMarkup: &markup,
	}
}

// answerInline answers an inline query. The button above the results opens the bot chat, and its
// text is also the hint of why the list is empty.
func (a *app) answerInline(queryID string, results []interface{}, button string) bool {
	if results == nil {
		results = make([]interface{}, 0)
	}
	config := tgbotapi.InlineConfig{
		InlineQueryID:     queryID,
		Results:           results,
		CacheTime:         1,
		IsPersonal:        true,
		SwitchPMText:      button,
		SwitchPMParameter: "inline_help",
	}
	if _, err := telegram.Request(a.bot, config); err != nil {
		log.Printf("Ответить на inline query: %v", err)
		return false
	}
	return true
}

func (a *app) inlineLang(user *tgbotapi.User) string {
	return a.observeLanguage(user, false, false)
}

func (a *app) handleChosenInlineResult(chosen *tgbotapi.ChosenInlineResult, updateID int) {
	a.handleChosenInlineResultAt(chosen, updateID, updateTiming{})
}

func (a *app) handleChosenInlineResultAt(chosen *tgbotapi.ChosenInlineResult, updateID int, timing updateTiming) {
	if chosen == nil || chosen.From == nil || a.inline == nil {
		return
	}
	lang := a.inlineLang(chosen.From)
	candidate, ok := a.inline.takeCandidate(chosen.ResultID, chosen.From.ID, updateID)
	if !ok {
		// The results were shown before a restart or too long ago; the loading text must not stay.
		if chosen.InlineMessageID != "" {
			a.editInlineText(chosen.InlineMessageID, locale.Text("inline_expired", lang))
		}
		return
	}
	op := candidate.operation
	if op == nil {
		op = timing.begin("inline", "inline")
	} else {
		op = op.selected(timing)
	}
	op.configure(pendingURL{Preview: mediaPreview{DurationSeconds: inlineDurationSeconds(candidate.Duration)}}, inlineFormat, inlineQuality)
	deliveryCtx := withMediaOperation(a.ctx, op)
	defer func() { a.finishMedia(deliveryCtx, chosen.From.ID, sourceHost(candidate.URL), op.first.Load()) }()
	// Chosen feedback confirms the sent result, not a query preview. A ready
	// audio has no keyboard; an article still needs a successful media edit.
	if candidate.readyAudio {
		logMediaElapsed(deliveryCtx, "inline_ready", "telegram", 0, 0, true, "cache_hit", true)
		op.delivered(deliveryCtx)
		a.store.recordTracks(nil, 1, true)
		if a.store != nil {
			a.store.increment(a.ctx, "cache_hits")
		}
		return
	}
	if chosen.InlineMessageID == "" {
		log.Printf("Inline-результат %s пришёл без inline_message_id: включи inline feedback в BotFather", chosen.ResultID)
		return
	}
	fileID := a.inline.cachedFileID(candidate.CacheKey)
	userID, messageID := chosen.From.ID, chosen.InlineMessageID
	if fileID == "" {
		if !a.beginUserDownload(userID) {
			a.editInlineText(messageID, inlineMessageText(locale.Text("user_download_active", lang), candidate))
			return
		}
		defer a.finishUserDownload(userID)
	}
	// The loading message remains cancellable until its media edit returns, even on a late hit.
	ctx, cancel := context.WithCancel(deliveryCtx)
	defer cancel()
	a.inline.setActive(chosen.ResultID, inlineActiveDownload{cancel: cancel, userID: userID, inlineMessageID: messageID})
	defer a.inline.clearActive(chosen.ResultID)
	if fileID != "" {
		if a.store != nil {
			a.store.increment(a.ctx, "cache_hits")
		}
		if err := a.editInlineAudio(ctx, messageID, fileID, true); err != nil && !a.showInlineCancellation(err, messageID, candidate, lang) {
			log.Printf("Заменить inline-сообщение на аудио: %v", err)
			a.editInlineText(messageID, inlineMessageText(locale.Text("inline_error", lang, "error", html.EscapeString(err.Error())), candidate))
		}
		return
	}
	a.downloadInline(ctx, userID, messageID, candidate, lang)
}

func (a *app) chosenVKVideoPreview(ctx context.Context, rawURL string) (mediaPreview, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	queued := time.Now()
	_, release, err := a.lookups.Acquire(ctx)
	logMediaStageContext(ctx, "lookup_queue", "inline", queued, 0, err == nil)
	if err != nil {
		return mediaPreview{}, err
	}
	defer release()
	preview, err := a.downloader.preview(ctx, rawURL)
	if err == nil && (preview.SourceID != vkVideoID(rawURL) || preview.IsPlaylist) {
		return mediaPreview{}, vkVideoUnavailable
	}
	return preview, err
}

// downloadInline caches a chosen track through the cache channel and turns its loading message
// into the audio. The cancel callback only signals the job and never overwrites a delivered track.
func (a *app) downloadInline(ctx context.Context, userID int64, messageID string, candidate inlineCandidate, lang string) {
	pending := pendingURL{URL: candidate.URL, Preview: mediaPreview{
		URL: candidate.URL, SourceID: candidate.SourceID, Extractor: candidate.Extractor,
		Title: candidate.Title, Artist: candidate.Artist, Thumbnail: candidate.Thumbnail,
		Duration: candidate.Duration, DurationSeconds: inlineDurationSeconds(candidate.Duration), TrackCount: 1,
	}}
	var entry cachedAudio
	var err error
	if candidate.deferredVK {
		pending.Preview, err = a.chosenVKVideoPreview(ctx, candidate.URL)
	}
	if err == nil {
		entry, err = a.ensureCachedAudio(ctx, pending, inlineFormat, inlineQuality, nil)
	}
	if err == nil {
		err = ctx.Err()
	}
	var oversized fileTooLargeError
	switch {
	case err == nil:
	case a.showInlineCancellation(err, messageID, candidate, lang):
		return
	case errors.Is(err, queue.ErrFull):
		a.editInlineText(messageID, inlineMessageText(locale.Text("queue_full", lang), candidate))
		return
	case errors.Is(err, errDiskFull):
		a.store.increment(a.ctx, "downloads_failed")
		a.reportError(errorReport{Stage: "disk", UserID: userID, URL: candidate.URL, Format: "mp3 320", Error: err.Error()})
		a.editInlineText(messageID, inlineMessageText(locale.Text("disk_busy", lang), candidate))
		return
	case errors.As(err, &oversized):
		// Too long for the limit is not a bot failure: it is counted, not reported.
		if a.store != nil {
			a.store.increment(a.ctx, "downloads_too_large")
			a.store.increment(a.ctx, "downloads_too_large_mp3")
		}
		a.editInlineText(messageID, inlineMessageText(locale.Text("inline_too_large", lang, "limit", humanSize(a.fileLimit(), lang)), candidate))
		return
	default:
		a.reportDownloadFailure(err.Error(), sourceHost(candidate.URL))
		a.reportError(errorReport{Stage: "inline", UserID: userID, URL: candidate.URL, Format: "mp3 320", Error: err.Error()})
		a.editInlineText(messageID, inlineMessageText(locale.Text("inline_error", lang, "error", html.EscapeString(localizedMediaError(err.Error(), lang))), candidate))
		return
	}
	if entry.Key != candidate.CacheKey && candidate.CacheKey != "" {
		alias := entry
		alias.Key = candidate.CacheKey
		if err := a.store.putCachedAudio(a.ctx, alias); err != nil {
			log.Printf("Сохранить inline file_id: %v", err)
		}
	}
	if err := a.editInlineAudio(ctx, messageID, entry.FileID, !entry.staged); err != nil {
		if a.showInlineCancellation(err, messageID, candidate, lang) {
			return
		}
		log.Printf("Заменить inline-сообщение на аудио: %v", err)
		a.reportError(errorReport{Stage: "inline_send", UserID: userID, URL: candidate.URL, Format: "mp3 320", Error: err.Error()})
		a.editInlineText(messageID, inlineMessageText(locale.Text("inline_error", lang, "error", html.EscapeString(err.Error())), candidate))
		if a.store != nil {
			a.store.increment(a.ctx, "downloads_failed")
		}
		return
	}
	if a.store != nil {
		a.store.increment(a.ctx, "downloads_ok")
	}
}

func (a *app) showInlineCancellation(err error, messageID string, candidate inlineCandidate, lang string) bool {
	var status string
	switch {
	case a.ctx.Err() != nil:
		status = "inline_interrupted"
	case errors.Is(err, context.Canceled):
		status = "inline_cancelled"
		if a.store != nil {
			a.store.increment(a.ctx, "downloads_cancelled")
		}
	default:
		return false
	}
	a.editInlineText(messageID, inlineMessageText(locale.Text(status, lang), candidate))
	return true
}

// editInlineAudio turns an inline message into a cached audio. The file keeps the title,
// performer and duration it was uploaded with, so no caption repeats them.
func (a *app) editInlineAudio(ctx context.Context, inlineMessageID, fileID string, cached bool) error {
	edit := tgbotapi.EditMessageMediaConfig{
		BaseEdit: tgbotapi.BaseEdit{InlineMessageID: inlineMessageID, ReplyMarkup: emptyInlineKeyboard()},
		Media:    tgbotapi.NewInputMediaAudio(tgbotapi.FileID(fileID)),
	}
	started := time.Now()
	response, err := telegram.RequestContext(ctx, a.bot, edit)
	confirmed := err == nil && response != nil && response.Ok && string(response.Result) == "true"
	logMediaStageContext(ctx, "telegram_file_id_send", "telegram", started, 0, confirmed, "cache_hit", cached)
	if confirmed {
		mediaOperationFromContext(ctx).delivered(ctx)
		a.store.recordTracks(nil, 1, cached)
	}
	return err
}

// editInlineText replaces the text of an inline message that is not audio yet and removes its
// cancel button.
func (a *app) editInlineText(inlineMessageID, text string) {
	edit := tgbotapi.EditMessageTextConfig{
		BaseEdit:  tgbotapi.BaseEdit{InlineMessageID: inlineMessageID, ReplyMarkup: emptyInlineKeyboard()},
		Text:      text,
		ParseMode: "HTML",
	}
	if _, err := telegram.Request(a.bot, edit); err != nil {
		log.Printf("Обновить inline-сообщение: %v", err)
	}
}

func emptyInlineKeyboard() *tgbotapi.InlineKeyboardMarkup {
	return &tgbotapi.InlineKeyboardMarkup{InlineKeyboard: [][]tgbotapi.InlineKeyboardButton{}}
}

// handleInlineCancel only stops the download; the download itself reports the cancellation.
func (a *app) handleInlineCancel(callback *tgbotapi.CallbackQuery) {
	if a.inline == nil || callback.From == nil || callback.InlineMessageID == "" {
		return
	}
	a.inline.cancelDownload(strings.TrimPrefix(callback.Data, "inline_cancel:"), callback.From.ID, callback.InlineMessageID)
}
