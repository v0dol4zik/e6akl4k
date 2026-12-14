package main

import (
	"context"
	"errors"
	"html"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/telegram"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const (
	notifyCallback        = "ntf:"
	noticeConfirmCallback = "ntc:"
	// noticeInterval paces a broadcast at 20 messages a second, below Telegram's bulk limit.
	noticeInterval = 50 * time.Millisecond
	// noticeProgressEvery is how often the admin's broadcast status is refreshed.
	noticeProgressEvery = 5 * time.Second
	pendingNoticeTTL    = 15 * time.Minute
	maxPendingNotices   = 32
)

// notice is what an admin posts: text with its formatting entities, or a message to copy.
type notice struct {
	Text      string
	Entities  []tgbotapi.MessageEntity
	FromChat  int64
	MessageID int
}

// pendingNotice is a /msgall waiting for the admin's confirmation.
type pendingNotice struct {
	notice
	AdminID   int64
	ChatID    int64
	ExpiresAt time.Time
}

var (
	errNoticeSkipped = errors.New("recipient no longer eligible")
	errNoticeConsent = errors.New("cannot verify notice consent")
)

type noticeReport struct {
	Total, Delivered, Unreachable, Failed int
	Skipped, VerificationFailed           int
}

func (r *noticeReport) add(userID int64, err error) {
	switch {
	case err == nil:
		r.Delivered++
	case errors.Is(err, errNoticeSkipped):
		r.Skipped++
	case errors.Is(err, errNoticeConsent):
		r.VerificationFailed++
	case noticeUnreachable(err):
		r.Unreachable++
	default:
		r.Failed++
		log.Printf("Не удалось доставить оповещение %d: %s", userID, redactTraceText(err.Error()))
	}
}

// noticeUnreachable recognizes users who blocked the bot, deleted their account or never
// opened a chat with it.
func noticeUnreachable(err error) bool {
	apiErr, ok := telegram.APIError(err)
	return ok && (apiErr.Code == 403 || apiErr.Code == 400 && strings.Contains(strings.ToLower(apiErr.Message), "chat not found"))
}

// noticeFromCommand takes the notice out of an admin command. The text after the command and
// skip more words (the target ID of /msg) keeps its formatting; without text, the replied-to
// message is copied as is, which also covers photos, videos and files.
func noticeFromCommand(message *tgbotapi.Message, skip int) (notice, bool) {
	cut := commandPrefixEnd(message.Text, skip)
	if body := strings.TrimRightFunc(message.Text[cut:], unicode.IsSpace); body != "" {
		return notice{Text: body, Entities: shiftEntities(message.Entities, utf16Len(message.Text[:cut]), utf16Len(body))}, true
	}
	if message.ReplyToMessage != nil && message.Chat != nil {
		return notice{FromChat: message.Chat.ID, MessageID: message.ReplyToMessage.MessageID}, true
	}
	return notice{}, false
}

// commandPrefixEnd returns the byte offset where the command, the next skip words and the
// spaces after them end.
func commandPrefixEnd(text string, skip int) int {
	offset := 0
	for word := 0; word <= skip; word++ {
		offset = len(text) - len(strings.TrimLeftFunc(text[offset:], unicode.IsSpace))
		end := strings.IndexFunc(text[offset:], unicode.IsSpace)
		if end < 0 {
			return len(text)
		}
		offset += end
	}
	return len(text) - len(strings.TrimLeftFunc(text[offset:], unicode.IsSpace))
}

// utf16Len measures text the way Telegram counts entity offsets.
func utf16Len(text string) int {
	length := 0
	for _, r := range text {
		length++
		if r > 0xFFFF {
			length++
		}
	}
	return length
}

// shiftEntities moves formatting entities from the command message onto the notice body,
// which starts shift UTF-16 units later and is limit units long. Custom emoji are dropped: the
// library does not carry their IDs, and Telegram refuses such an entity without one.
func shiftEntities(entities []tgbotapi.MessageEntity, shift, limit int) []tgbotapi.MessageEntity {
	var shifted []tgbotapi.MessageEntity
	for _, entity := range entities {
		start, end := max(entity.Offset-shift, 0), min(entity.Offset+entity.Length-shift, limit)
		if end <= start || entity.Type == "custom_emoji" {
			continue
		}
		entity.Offset, entity.Length = start, end-start
		shifted = append(shifted, entity)
	}
	return shifted
}

func noticeExcerpt(n notice) string {
	if n.Text == "" {
		return "копия сообщения " + strconv.Itoa(n.MessageID)
	}
	return shortenRunes(n.Text, 200)
}

func (a *app) deliverNotice(n notice, chatID int64, markup *tgbotapi.InlineKeyboardMarkup) error {
	_, err := telegram.Send(a.bot, n.config(chatID, markup))
	return err
}

func (a *app) deliverRecipientNotice(n notice, recipient noticeRecipient) error {
	id := recipient.UserID
	config := n.config(id, notifyKeyboard(id, false, true, recipient.Lang))
	message, err := telegram.SendChecked(a.ctx, a.bot, config, func() error {
		// The read finishes before each attempt. An opt-out after this check
		// cannot prevent a request already being submitted to Telegram.
		allowed, err := a.store.broadcastAllowed(a.ctx, id)
		if a.ctx.Err() != nil {
			return a.ctx.Err()
		}
		if err != nil {
			log.Printf("Ошибка проверки подписки на оповещения: %s", redactTraceText(err.Error()))
			return errNoticeConsent
		}
		if !allowed {
			return errNoticeSkipped
		}
		return nil
	})
	// The SDK also decodes null and empty results without an error.
	if err == nil && message.MessageID <= 0 {
		return errors.New("Telegram did not confirm a notice message ID")
	}
	return err
}

func (n notice) config(chatID int64, markup *tgbotapi.InlineKeyboardMarkup) tgbotapi.Chattable {
	if n.Text != "" {
		message := tgbotapi.NewMessage(chatID, n.Text)
		message.Entities = n.Entities
		if markup != nil {
			message.ReplyMarkup = *markup
		}
		return message
	}
	copied := tgbotapi.NewCopyMessage(chatID, n.FromChat, n.MessageID)
	if markup != nil {
		copied.ReplyMarkup = *markup
	}
	return copied
}

// notifyKeyboard is the switch that mutes or unmutes notices. Under a notice (onNotice) it only
// swaps the button; in the /notify menu it also rewrites the status text.
func notifyKeyboard(userID int64, off, onNotice bool, lang string) *tgbotapi.InlineKeyboardMarkup {
	label, action := locale.Text("btn_notify_off", lang), "off"
	if off {
		label, action = locale.Text("btn_notify_on", lang), "on"
	}
	data := notifyCallback + strconv.FormatInt(userID, 10) + ":" + action
	if onNotice {
		data += ":n"
	}
	markup := tgbotapi.NewInlineKeyboardMarkup(tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(label, data)))
	return &markup
}

func notifyStatusText(off bool, lang string) string {
	if off {
		return locale.Text("notify_status_off", lang)
	}
	return locale.Text("notify_status_on", lang)
}

// handleNotifyCommand serves /notify: without arguments it shows the current state, "on" and
// "off" change it.
func (a *app) handleNotifyCommand(message *tgbotapi.Message, lang string) {
	chatID, userID := message.Chat.ID, message.From.ID
	if a.store == nil {
		a.sendText(chatID, locale.Text("action_unavailable", lang), "", nil)
		return
	}
	off := a.store.notificationsOff(a.ctx, userID)
	switch strings.ToLower(strings.TrimSpace(message.CommandArguments())) {
	case "on", "вкл", "включить":
		off = false
	case "off", "выкл", "выключить":
		off = true
	default:
		a.sendText(chatID, notifyStatusText(off, lang), "HTML", notifyKeyboard(userID, off, false, lang))
		return
	}
	if err := a.store.setNotificationsOff(a.ctx, userID, off); err != nil {
		log.Printf("Сохранить настройку оповещений %d: %v", userID, err)
		a.sendText(chatID, locale.Text("action_unavailable", lang), "", nil)
		return
	}
	a.sendText(chatID, notifyStatusText(off, lang), "HTML", notifyKeyboard(userID, off, false, lang))
}

// handleNotifyCallback serves "ntf:<user>:<on|off>[:n]"; presses by anyone but the owner of the
// switch are ignored.
func (a *app) handleNotifyCallback(callback *tgbotapi.CallbackQuery) {
	userID := callback.From.ID
	parts := strings.Split(strings.TrimPrefix(callback.Data, notifyCallback), ":")
	if a.store == nil || len(parts) < 2 || parts[0] != strconv.FormatInt(userID, 10) || parts[1] != "on" && parts[1] != "off" {
		return
	}
	lang, off := a.langOrDefault(userID), parts[1] == "off"
	if err := a.store.setNotificationsOff(a.ctx, userID, off); err != nil {
		log.Printf("Сохранить настройку оповещений %d: %v", userID, err)
		a.sendText(userID, locale.Text("action_unavailable", lang), "", nil)
		return
	}
	if len(parts) == 3 && parts[2] == "n" && callback.Message != nil && callback.Message.Chat != nil {
		edit := tgbotapi.NewEditMessageReplyMarkup(callback.Message.Chat.ID, callback.Message.MessageID, *notifyKeyboard(userID, off, true, lang))
		if _, err := telegram.Send(a.bot, edit); err == nil {
			return
		}
		a.sendText(userID, notifyStatusText(off, lang), "HTML", notifyKeyboard(userID, off, false, lang))
		return
	}
	a.safeEdit(callback, notifyStatusText(off, lang), "HTML", notifyKeyboard(userID, off, false, lang))
}

// handleBroadcastCommand serves the admin-only /msgall: it shows the notice exactly as users
// will get it and asks to confirm before anything is sent.
func (a *app) handleBroadcastCommand(message *tgbotapi.Message, lang string) {
	chatID, adminID := message.Chat.ID, message.From.ID
	n, ok := noticeFromCommand(message, 0)
	if !ok {
		a.sendText(chatID, adminUsage(lang, "/msgall <текст> — или ответом на сообщение"), "HTML", nil)
		return
	}
	recipients, muted, err := a.store.noticeRecipients(a.ctx, adminID)
	if err != nil {
		a.adminStoreError(message, err)
		return
	}
	if len(recipients) == 0 {
		a.sendText(chatID, locale.Text("notice_no_recipients", lang), "", nil)
		return
	}
	key, err := a.storeNotice(pendingNotice{notice: n, AdminID: adminID, ChatID: chatID})
	if err != nil {
		a.adminStoreError(message, err)
		return
	}
	a.sendText(chatID, locale.Text("notice_preview", lang), "", nil)
	if err := a.deliverNotice(n, chatID, nil); err != nil {
		a.takeNotice(key, adminID)
		a.sendText(chatID, locale.Text("notice_failed", lang, "error", html.EscapeString(err.Error())), "HTML", nil)
		return
	}
	markup := tgbotapi.NewInlineKeyboardMarkup(tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_notice_send", lang), noticeConfirmCallback+key+":go"),
		tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_notice_cancel", lang), noticeConfirmCallback+key+":no"),
	))
	a.sendText(chatID, locale.Text("notice_confirm", lang, "count", strconv.Itoa(len(recipients)), "muted", strconv.Itoa(muted)), "HTML", &markup)
}

// handleNoticeConfirm serves "ntc:<key>:<go|no>". Only the admin who wrote the notice can send
// it, and only while still an admin. The broadcast runs in the background, so the update is
// finished at once and a restart never replays it.
func (a *app) handleNoticeConfirm(callback *tgbotapi.CallbackQuery) {
	adminID := callback.From.ID
	if a.store == nil || !a.isAdmin(adminID) || !inOwnPrivateChat(callback.Message, adminID) {
		return
	}
	lang := a.langOrDefault(adminID)
	key, action, _ := strings.Cut(strings.TrimPrefix(callback.Data, noticeConfirmCallback), ":")
	pending, ok := a.takeNotice(key, adminID)
	if !ok {
		a.sendText(adminID, locale.Text("action_unavailable", lang), "", nil)
		return
	}
	if action != "go" {
		a.safeEdit(callback, locale.Text("notice_cancelled", lang), "", nil)
		return
	}
	if !a.beginBroadcast() {
		a.restoreNotice(key, pending)
		a.sendText(adminID, locale.Text("notice_busy", lang), "", nil)
		return
	}
	recipients, _, err := a.store.noticeRecipients(a.ctx, adminID)
	if err != nil || len(recipients) == 0 {
		a.endBroadcast()
		text := locale.Text("notice_no_recipients", lang)
		if err != nil {
			text = locale.Text("notice_failed", lang, "error", html.EscapeString(err.Error()))
		}
		a.safeEdit(callback, text, "HTML", nil)
		return
	}
	status := a.safeEdit(callback, locale.Text("notice_progress", lang, "done", "0", "total", strconv.Itoa(len(recipients))), "HTML", nil)
	a.store.audit(a.ctx, adminID, "msgall", 0, strconv.Itoa(len(recipients))+": "+noticeExcerpt(pending.notice))
	go a.runBroadcast(pending.notice, pending.ChatID, status, recipients, lang)
}

func (a *app) runBroadcast(n notice, chatID int64, status *tgbotapi.Message, recipients []noticeRecipient, lang string) {
	defer a.endBroadcast()
	report := noticeReport{Total: len(recipients)}
	pace := time.NewTicker(noticeInterval)
	defer pace.Stop()
	progressAt := time.Now().Add(noticeProgressEvery)
	processed := 0
	for i, recipient := range recipients {
		if i > 0 {
			select {
			case <-a.ctx.Done():
			case <-pace.C:
			}
		}
		if a.ctx.Err() != nil {
			break
		}
		err := a.deliverRecipientNotice(n, recipient)
		if a.ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			break
		}
		report.add(recipient.UserID, err)
		processed++
		if status != nil && i+1 < len(recipients) && time.Now().After(progressAt) {
			progressAt = time.Now().Add(noticeProgressEvery)
			edit := tgbotapi.NewEditMessageText(status.Chat.ID, status.MessageID, locale.Text("notice_progress", lang, "done", strconv.Itoa(i+1), "total", strconv.Itoa(report.Total)))
			edit.ParseMode = "HTML"
			_, _ = telegram.Send(a.bot, edit)
		}
	}
	title := "notice_done_title"
	unprocessed := report.Total - processed
	if unprocessed > 0 {
		title = "notice_stopped_title"
	}
	log.Printf("Рассылка: доставлено %d из %d, недоступны %d, ошибок доставки %d, пропущено %d, ошибок проверки %d, не обработано %d",
		report.Delivered, report.Total, report.Unreachable, report.Failed, report.Skipped, report.VerificationFailed, unprocessed)
	a.replaceStatusText(chatID, status, locale.Text(title, lang)+"\n"+locale.Text("notice_report", lang,
		"delivered", strconv.Itoa(report.Delivered), "total", strconv.Itoa(report.Total),
		"unreachable", strconv.Itoa(report.Unreachable), "failed", strconv.Itoa(report.Failed),
		"skipped", strconv.Itoa(report.Skipped), "verification", strconv.Itoa(report.VerificationFailed),
		"unprocessed", strconv.Itoa(unprocessed)))
}

// /msg uses the same eligibility and confirmation rules as /msgall. Only the
// administrator's own broadcast preview bypasses the recipient check.
func (a *app) handleDirectNoticeCommand(message *tgbotapi.Message, lang string) {
	chatID := message.Chat.ID
	target, _, ok := parseAdminTarget(message.CommandArguments())
	n, hasNotice := noticeFromCommand(message, 1)
	if !ok || !hasNotice {
		a.sendText(chatID, adminUsage(lang, "/msg <tg_id> <текст> — или ответом на сообщение"), "HTML", nil)
		return
	}
	id := strconv.FormatInt(target, 10)
	err := a.deliverRecipientNotice(n, noticeRecipient{UserID: target, Lang: a.langOrDefault(target)})
	switch {
	case err == nil:
		a.confirmDirectNotice(message.From.ID, target, noticeExcerpt(n))
		a.adminResult(message, "notice_sent_one", "id", id)
	case errors.Is(err, errNoticeSkipped):
		a.adminResult(message, "notice_inactive_one", "id", id)
	case errors.Is(err, errNoticeConsent):
		a.adminResult(message, "notice_check_failed", "id", id)
	case noticeUnreachable(err):
		a.adminResult(message, "notice_unreachable_one", "id", id)
	default:
		log.Printf("Не удалось подтвердить оповещение %d: %s", target, redactTraceText(err.Error()))
		a.adminResult(message, "notice_unconfirmed_one", "id", id)
	}
}

func (a *app) storeNotice(pending pendingNotice) (string, error) {
	key, err := randomID()
	if err != nil {
		return "", err
	}
	a.restoreNotice(key, pending)
	return key, nil
}

func (a *app) restoreNotice(key string, pending pendingNotice) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.notices == nil {
		a.notices = make(map[string]pendingNotice)
	}
	now := time.Now()
	for other, stored := range a.notices {
		if now.After(stored.ExpiresAt) || len(a.notices) >= maxPendingNotices {
			delete(a.notices, other)
		}
	}
	if pending.ExpiresAt.IsZero() {
		pending.ExpiresAt = now.Add(pendingNoticeTTL)
	}
	a.notices[key] = pending
}

// takeNotice consumes a pending notice of this admin; other admins' notices are left alone.
func (a *app) takeNotice(key string, adminID int64) (pendingNotice, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	pending, ok := a.notices[key]
	if !ok || pending.AdminID != adminID || pending.ChatID != adminID {
		return pendingNotice{}, false
	}
	delete(a.notices, key)
	return pending, time.Now().Before(pending.ExpiresAt)
}

// beginBroadcast lets one broadcast run at a time.
func (a *app) beginBroadcast() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.broadcasting {
		return false
	}
	a.broadcasting = true
	return true
}

func (a *app) endBroadcast() {
	a.mu.Lock()
	a.broadcasting = false
	a.mu.Unlock()
}

// Like media confirmations, persist even when shutdown races a positive reply.
func (a *app) confirmDirectNotice(actor, target int64, details string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	r := a.receiptFor(actor)
	if r == nil {
		a.store.audit(ctx, actor, "msg", target, details)
		return
	}
	r.noticeDelivered = true
	if err := a.store.finishDirectNotice(ctx, r.id, actor, target, details); err != nil {
		log.Printf("Сохранить подтверждение и аудит /msg для update %d: %v", r.id, err)
		// Don't resend a delivered message just because the audit write failed.
		if err := a.store.finishUpdate(ctx, r.id, true); err != nil {
			log.Printf("Завершить /msg для update %d: %v", r.id, err)
		}
	}
}
