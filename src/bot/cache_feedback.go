package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"musicbot/src/internal/telegram"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// The current message is preferred. Once it is gone, only retry a replacement
// that Telegram explicitly rejected, never an ambiguous sendMessage failure.
type cacheFeedback struct {
	cancel    context.CancelFunc
	chatID    int64
	messageID int
	text      string
	markup    *tgbotapi.InlineKeyboardMarkup
}

func (f *cacheFeedback) send(ctx context.Context, bot *tgbotapi.BotAPI) error {
	send := func(config tgbotapi.Chattable) error {
		attempt, cancel := context.WithTimeout(ctx, cancelFeedbackTimeout)
		defer cancel()
		// Informational messages have no expiring choice. Keep the standard
		// retry policy for those; never sleep on a keyboard's rate limit.
		call := telegram.SendOnceContext
		if f.markup == nil {
			call = telegram.SendContext
		}
		_, err := call(attempt, bot, config)
		return err
	}
	if f.messageID != 0 {
		edit := tgbotapi.NewEditMessageText(f.chatID, f.messageID, f.text)
		edit.ReplyMarkup = f.markup
		edit.ParseMode = "HTML"
		err := send(edit)
		if err == nil || strings.Contains(err.Error(), "message is not modified") {
			return nil
		}
		if api, ok := telegram.APIError(err); ok && (api.Code == http.StatusTooManyRequests || api.RetryAfter > 0) {
			return err
		}
		f.messageID = 0
	}
	msg := tgbotapi.NewMessage(f.chatID, f.text)
	msg.ParseMode = "HTML"
	if f.markup != nil {
		msg.ReplyMarkup = *f.markup
	}
	return send(msg)
}

// tryCacheFeedback returns true only when the timer took ownership of release.
// A single deferred attempt is enough: a second 429 must not start another timer.
func (a *app) tryCacheFeedback(ctx context.Context, key string, userID int64, expires time.Time, f *cacheFeedback, release func()) bool {
	if !time.Now().Before(expires) {
		return false
	}
	ctx, stop := context.WithDeadline(ctx, expires)
	err := f.send(ctx, a.bot)
	api, ok := telegram.APIError(err)
	// Check seconds before conversion to avoid overflowing time.Duration.
	if ctx.Err() != nil || !ok || api.Code != http.StatusTooManyRequests || api.RetryAfter <= 0 || api.RetryAfter > int(pendingURLTTL/time.Second) {
		stop()
		return false
	}
	delay := time.Duration(api.RetryAfter) * time.Second
	a.mu.Lock()
	req, exists := a.urls[key]
	if !exists || req.UserID != userID || req.ChatID != f.chatID || req.feedback != nil || delay >= time.Until(req.ExpiresAt) {
		a.mu.Unlock()
		stop()
		return false
	}
	req.feedback = f
	a.urls[key] = req
	a.mu.Unlock()
	timer := time.NewTimer(delay)
	go func() {
		defer release()
		defer stop()
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			if req, valid := a.getURL(key, userID, f.chatID); valid && req.feedback == f && ctx.Err() == nil {
				_ = f.send(ctx, a.bot)
			}
		}
		a.mu.Lock()
		if current, ok := a.urls[key]; ok && current.feedback == f {
			if ctx.Err() != nil {
				a.removeURLLocked(key)
			} else {
				current.feedback = nil
				a.urls[key] = current
			}
		}
		a.mu.Unlock()
	}()
	return true
}
