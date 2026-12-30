package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
	"musicbot/src/internal/telegram"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const maxVoiceBytes = 2 << 20

var errTelegramFileTooLarge = errors.New("Telegram file exceeds download limit")

func newVoiceFileClient() *http.Client {
	return &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (a *app) handleVoiceRecognition(message *tgbotapi.Message) {
	chatID, userID := message.Chat.ID, message.From.ID
	lang, ok := a.getLang(userID)
	if !ok {
		a.sendText(chatID, locale.ChooseLanguageText, "", languageKeyboard())
		return
	}
	if allowed, retry := a.limiter.Allow(userID); !allowed {
		if a.store != nil {
			a.store.increment(a.ctx, "rate_limited")
		}
		a.sendText(chatID, locale.Text("rate_limited", lang, "seconds", strconv.Itoa(int(retry.Seconds())+1)), "", nil)
		return
	}
	switch {
	case message.Voice.Duration < 3:
		a.sendText(chatID, locale.Text("recognition_too_short", lang), "", nil)
		return
	case message.Voice.Duration > 60:
		a.sendText(chatID, locale.Text("recognition_too_long", lang), "", nil)
		return
	case message.Voice.FileSize > maxVoiceBytes:
		a.sendText(chatID, locale.Text("recognition_too_large", lang), "", nil)
		return
	}
	if !a.beginUserDownload(userID) {
		a.sendText(chatID, locale.Text("user_download_active", lang), "", nil)
		return
	}
	defer a.finishUserDownload(userID)
	status := a.sendText(chatID, locale.Text("recognition_listening", lang), "HTML", nil)
	ctx, cancel := context.WithTimeout(a.ctx, 90*time.Second)
	defer cancel()
	op := a.currentTiming(userID).begin("single", "voice")
	ctx = withMediaOperation(ctx, op)
	track, err := a.recognizeVoice(ctx, message.Voice.FileID)
	logMediaStageContext(ctx, "voice_recognition", "shazam", op.started, 0, err == nil)
	if err != nil {
		a.voiceRecognitionError(chatID, userID, lang, status, err)
		return
	}
	a.presentRecognizedTrack(ctx, chatID, userID, status, track, false)
}

func (a *app) presentRecognizedTrack(ctx context.Context, chatID, userID int64, status *tgbotapi.Message, track recognizedTrack, forceChoices bool) {
	op := mediaOperationFromContext(ctx)
	if op == nil {
		op = a.currentTiming(userID).begin("single", "voice")
		ctx = withMediaOperation(ctx, op)
	}
	lang := a.langOrDefault(userID)
	label := html.EscapeString(track.Title)
	if track.Artist != "" {
		label = html.EscapeString(track.Artist) + " — " + label
	}
	caption := locale.Text("recognition_found", lang, "track", label)
	a.replaceStatusText(chatID, status, caption+"\n"+locale.Text("searching", lang))
	query := musicSearchQuery(mediaPreview{Title: track.Title, Artist: track.Artist})
	lookupCtx, cancelLookup := context.WithTimeout(ctx, 20*time.Second)
	// The voice duration describes the sample, not the full song, so it must not affect ranking.
	candidates, err := a.runRankedLookup(lookupCtx, query, 0)
	cancelLookup()
	if errors.Is(err, errNothingFound) {
		a.replaceStatusText(chatID, status, caption+"\n"+locale.Text("recognition_no_source", lang))
		return
	}
	if err != nil {
		a.voiceRecognitionError(chatID, userID, lang, status, err)
		return
	}
	if a.store != nil {
		a.store.increment(a.ctx, "searches")
	}
	if !forceChoices && !track.Uncertain && len(candidates) > 0 && candidates[0].Match == "exact" && candidates[0].Confidence >= 85 {
		key, err := a.storeRecognizedCandidate(op, chatID, userID, candidates[0])
		if err != nil {
			a.voiceRecognitionError(chatID, userID, lang, status, err)
			return
		}
		markup, err := a.recognitionRetryMarkup(chatID, userID, track, forceChoices, lang)
		if err != nil {
			a.voiceRecognitionError(chatID, userID, lang, status, err)
			return
		}
		a.editRecognitionStatus(chatID, status, caption, markup)
		a.downloadForActiveUser(userID, chatID, key, "mp3", "320", lang, nil)
		return
	}
	keys := make([]string, 0, len(candidates))
	choices := make([]inlineCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		key, err := a.storeRecognizedCandidate(op, chatID, userID, candidate)
		if err != nil {
			a.voiceRecognitionError(chatID, userID, lang, status, err)
			return
		}
		keys, choices = append(keys, key), append(choices, candidate)
	}
	if len(keys) == 0 {
		a.replaceStatusText(chatID, status, caption+"\n"+locale.Text("recognition_no_source", lang))
		return
	}
	markup := searchKeyboard(keys, choices, lang)
	for i, key := range keys {
		data := "dl:mp3:320:" + key
		markup.InlineKeyboard[i][0].CallbackData = &data
	}
	retryMarkup, err := a.recognitionRetryMarkup(chatID, userID, track, forceChoices, lang)
	if err != nil {
		a.voiceRecognitionError(chatID, userID, lang, status, err)
		return
	}
	if retryMarkup != nil {
		markup.InlineKeyboard = append(markup.InlineKeyboard, retryMarkup.InlineKeyboard...)
	}
	text := caption + "\n" + locale.Text("recognition_choose", lang)
	shown := a.showChoiceKeyboard(chatID, status, text, markup, keys...)
	logMediaStageContext(ctx, "search_results", "telegram", op.started, 0, shown)
}

func (a *app) recognitionRetryMarkup(chatID, userID int64, track recognizedTrack, forceChoices bool, lang string) (*tgbotapi.InlineKeyboardMarkup, error) {
	// The first result can always be reopened as manual YouTube choices. On a
	// manual page the button remains only while another Shazam alternative exists.
	if forceChoices && len(track.Alternatives) == 0 {
		return nil, nil
	}
	current := track
	key, err := a.storeURL(pendingURL{ChatID: chatID, UserID: userID, Recognition: &current})
	if err != nil {
		return nil, err
	}
	markup := tgbotapi.NewInlineKeyboardMarkup(tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData(locale.Text("recognition_retry", lang), "recognition_retry:"+key),
	))
	return &markup, nil
}

func (a *app) editRecognitionStatus(chatID int64, status *tgbotapi.Message, text string, markup *tgbotapi.InlineKeyboardMarkup) {
	if status != nil && markup != nil {
		edit := tgbotapi.NewEditMessageTextAndMarkup(chatID, status.MessageID, text, *markup)
		edit.ParseMode = "HTML"
		if _, err := telegram.Send(a.bot, edit); err == nil {
			return
		}
	}
	a.sendText(chatID, text, "HTML", markup)
}

func (a *app) handleRecognitionRetry(callback *tgbotapi.CallbackQuery) {
	if callback.Message == nil || callback.Message.Chat == nil {
		return
	}
	chatID, userID := callback.Message.Chat.ID, callback.From.ID
	pending, ok := a.popURL(strings.TrimPrefix(callback.Data, "recognition_retry:"), userID, chatID)
	if !ok || pending.Recognition == nil {
		return
	}
	track := *pending.Recognition
	if len(track.Alternatives) > 0 {
		next := track.Alternatives[0]
		next.Alternatives = track.Alternatives[1:]
		track = next
	}
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	a.presentRecognizedTrack(ctx, chatID, userID, callback.Message, track, true)
}

func (a *app) storeRecognizedCandidate(op *mediaOperation, chatID, userID int64, candidate inlineCandidate) (string, error) {
	preview := mediaPreview{URL: candidate.URL, Title: candidate.Title, Artist: candidate.Artist,
		Duration: candidate.Duration, DurationSeconds: inlineDurationSeconds(candidate.Duration),
		TrackCount: 1, SourceID: candidate.SourceID, Extractor: candidate.Extractor}
	return a.storeURL(pendingURL{operation: op, URL: candidate.URL, ChatID: chatID, UserID: userID, Preview: preview})
}

func (a *app) voiceRecognitionError(chatID, userID int64, lang string, status *tgbotapi.Message, err error) {
	if a.ctx.Err() != nil {
		return
	}
	key := "recognition_error"
	switch {
	case errors.Is(err, errMusicNotRecognized):
		key = "recognition_not_found"
	case errors.Is(err, errTelegramFileTooLarge):
		key = "recognition_too_large"
	case errors.Is(err, errInvalidVoiceAudio):
		key = "recognition_invalid_audio"
	case errors.Is(err, context.DeadlineExceeded):
		key = "recognition_timeout"
	case errors.Is(err, queue.ErrFull):
		key = "queue_full"
	default:
		if errors.Is(err, errRecognitionUnavailable) {
			key = "recognition_unavailable"
		} else if errors.Is(err, errRecognitionTransient) {
			key = "recognition_transient"
		} else {
			a.reportError(errorReport{Stage: "recognition", ChatID: chatID, UserID: userID, Error: err.Error()})
		}
	}
	a.replaceStatusText(chatID, status, locale.Text(key, lang))
}

func (a *app) recognizeVoice(ctx context.Context, fileID string) (recognizedTrack, error) {
	_, release, err := a.lookups.Acquire(ctx)
	if err != nil {
		if errors.Is(err, queue.ErrFull) && a.store != nil {
			a.store.increment(a.ctx, "queue_rejected")
		}
		return recognizedTrack{}, err
	}
	defer release()
	session, err := os.MkdirTemp("", "musicbot-recognition-")
	if err != nil {
		return recognizedTrack{}, errors.New("create recognition temporary directory failed")
	}
	defer os.RemoveAll(session)
	path := filepath.Join(session, "voice")
	if err := a.downloadVoiceFile(ctx, fileID, path); err != nil {
		return recognizedTrack{}, err
	}
	return a.recognizer.recognize(ctx, path)
}

type voiceMetadataClient struct {
	ctx  context.Context
	base tgbotapi.HTTPClient
}

func (c voiceMetadataClient) Do(request *http.Request) (*http.Response, error) {
	return c.base.Do(request.WithContext(c.ctx))
}

func (a *app) downloadVoiceFile(ctx context.Context, fileID, path string) error {
	return a.downloadTelegramFile(ctx, fileID, path, maxVoiceBytes)
}

func (a *app) telegramFile(ctx context.Context, fileID string) (tgbotapi.File, error) {
	// A client copy gives getFile this job's context without changing the shared bot client.
	bot := *a.bot
	bot.Client = voiceMetadataClient{ctx: ctx, base: bot.Client}
	return bot.GetFile(tgbotapi.FileConfig{FileID: fileID})
}

func (a *app) downloadTelegramFile(ctx context.Context, fileID, path string, limit int64) error {
	file, err := a.telegramFile(ctx, fileID)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Telegram getFile failed")
	}
	if int64(file.FileSize) > limit {
		return errTelegramFileTooLarge
	}
	if a.cfg.TelegramAPIURL != "" && filepath.IsAbs(file.FilePath) {
		return a.copyLocalTelegramFile(ctx, file.FilePath, path, limit)
	}
	address, err := voiceFileURL(a.cfg.TelegramAPIURL, a.bot.Token, file.FilePath)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return errors.New("create Telegram download request failed")
	}
	response, err := a.voiceFiles.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Telegram download failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Telegram download: HTTP %d", response.StatusCode)
	}
	if response.ContentLength > limit {
		return errTelegramFileTooLarge
	}
	return saveTelegramFile(ctx, response.Body, path, limit)
}

// Local Bot API servers return absolute paths, without a /file HTTP endpoint. The
// read-only shared directory is restricted to this bot's token, and os.Root prevents
// symlinks from escaping it. Never include these paths (which contain the token) in errors.
func (a *app) copyLocalTelegramFile(ctx context.Context, filePath, destination string, limit int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.cfg.TelegramFileDir == "" {
		return errRecognitionUnavailable
	}
	token := a.bot.Token
	if token == "" || token == "." || token == ".." || strings.ContainsAny(token, "/\\\x00\r\n") {
		return errors.New("invalid Telegram file path")
	}
	base := filepath.Join(a.cfg.TelegramFileDir, token)
	if !filepath.IsAbs(filePath) || filepath.Clean(filePath) != filePath {
		return errors.New("invalid Telegram file path")
	}
	relative, err := filepath.Rel(base, filePath)
	if err != nil || !filepath.IsLocal(relative) || relative == "." {
		return errors.New("invalid Telegram file path")
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return errRecognitionUnavailable
	}
	defer root.Close()
	// Nonblocking open ensures a malformed server path pointing at a FIFO cannot
	// hang a worker. Only regular files are accepted below.
	input, err := root.OpenFile(relative, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New("open local Telegram sample failed")
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errInvalidVoiceAudio
	}
	if info.Size() > limit {
		return errTelegramFileTooLarge
	}
	return saveTelegramFile(ctx, input, destination, limit)
}

func saveTelegramFile(ctx context.Context, input io.Reader, path string, limit int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	output, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.New("create Telegram file failed")
	}
	n, copyErr := io.Copy(output, io.LimitReader(archiveReader{ctx: ctx, Reader: input}, limit+1))
	closeErr := output.Close()
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case n > limit:
		return errTelegramFileTooLarge
	case copyErr != nil || closeErr != nil:
		return errors.New("save Telegram sample failed")
	case n == 0:
		return errInvalidVoiceAudio
	}
	return nil
}

// Relative cloud/proxy paths stay on the configured server. Absolute local Bot API
// paths go through copyLocalTelegramFile instead.
func voiceFileURL(apiURL, token, filePath string) (string, error) {
	if filePath == "" || strings.Contains(filePath, "://") || strings.ContainsAny(filePath, "\\\x00\r\n?#") || strings.HasPrefix(filePath, "/") {
		return "", errors.New("invalid Telegram voice file path")
	}
	parts := strings.Split(filePath, "/")
	for i, part := range parts {
		if part == "." || part == ".." {
			return "", errors.New("invalid Telegram voice file path")
		}
		parts[i] = url.PathEscape(part)
	}
	return firstNonEmpty(apiURL, "https://api.telegram.org") + "/file/bot" + token + "/" + strings.Join(parts, "/"), nil
}
