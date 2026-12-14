package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/telegram"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type noticeCall struct {
	method, chatID, text, entities, fromChat, messageID, markup string
}

// noticeTelegram records sends, copies and edits; chats listed in blocked answer 403 as a user
// who blocked the bot.
type noticeTelegram struct {
	mu      sync.Mutex
	blocked map[string]bool
	calls   []noticeCall
	onSend  func(string, http.ResponseWriter) bool
}

func (n *noticeTelegram) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		method := filepath.Base(r.URL.Path)
		switch method {
		case "getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot","username":"testbot"}}`)
			return
		case "sendMessage", "copyMessage", "editMessageText", "editMessageReplyMarkup":
		default:
			fmt.Fprint(w, `{"ok":true,"result":true}`)
			return
		}
		chatID := r.FormValue("chat_id")
		n.mu.Lock()
		n.calls = append(n.calls, noticeCall{method, chatID, r.FormValue("text"), r.FormValue("entities"), r.FormValue("from_chat_id"), r.FormValue("message_id"), r.FormValue("reply_markup")})
		blocked := n.blocked[chatID]
		n.mu.Unlock()
		if n.onSend != nil && (method == "sendMessage" || method == "copyMessage") && n.onSend(chatID, w) {
			return
		}
		if blocked && (method == "sendMessage" || method == "copyMessage") {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`)
			return
		}
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":7,"date":1,"chat":{"id":%s,"type":"private"},"text":"x"}}`, chatID)
	})
}

func (n *noticeTelegram) snapshot() []noticeCall {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := n.calls
	n.calls = nil
	return out
}

// waitFor polls until a call matching the condition arrives and returns the calls up to it.
func (n *noticeTelegram) waitFor(t *testing.T, match func(noticeCall) bool) []noticeCall {
	t.Helper()
	var seen []noticeCall
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		seen = append(seen, n.snapshot()...)
		for _, call := range seen {
			if match(call) {
				return seen
			}
		}
	}
	t.Fatalf("the awaited call never came: %#v", seen)
	return nil
}

// newNoticeTestApp has owner 10, users 11, 14 (blocked the bot) and 15 (Russian), user 12 who
// muted notices.
func newNoticeTestApp(t *testing.T) (*app, *store, *noticeTelegram) {
	t.Helper()
	dir := t.TempDir()
	state, err := openStore(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	telegram := &noticeTelegram{blocked: map[string]bool{"14": true}}
	application := newCookieTestApp(t, &cookieTestTelegram{}, state, dir)
	bot, err := tgbotapi.NewBotAPIWithClient("token", "https://telegram.test/bot%s/%s", handlerClient{handler: telegram.handler()})
	if err != nil {
		t.Fatal(err)
	}
	application.bot = bot
	for _, userID := range []int64{12, 14} {
		application.setLang(userID, "en")
	}
	application.setLang(15, "ru")
	ctx := context.Background()
	if err := state.setNotificationsOff(ctx, 12, true); err != nil {
		t.Fatal(err)
	}
	return application, state, telegram
}

func TestNoticeCommandsAreAdminOnly(t *testing.T) {
	application, state, telegram := newNoticeTestApp(t)
	application.handleMessage(lastfmCommand(11, "/msgall hello everyone"))
	application.handleMessage(lastfmCommand(11, "/msg 15 hello"))
	calls := telegram.snapshot()
	if len(calls) != 2 {
		t.Fatalf("a regular user must only be refused: %#v", calls)
	}
	for _, call := range calls {
		if call.chatID != "11" || call.text != locale.Text("admin_forbidden", "en") {
			t.Fatalf("a regular user must only be refused: %#v", calls)
		}
	}

	application.handleMessage(lastfmCommand(10, "/msgall hello everyone"))
	key := between(telegram.snapshot()[2].markup, `"`+noticeConfirmCallback, `:go"`)
	if key == "" {
		t.Fatal("the admin must get a confirmation")
	}
	application.handleCallback(lastfmCallback(11, noticeConfirmCallback+key+":go"))
	if calls := telegram.snapshot(); len(calls) != 0 {
		t.Fatalf("a regular user must not send someone's notice: %#v", calls)
	}
	// A second admin cannot send the notice of the first one either.
	if _, err := state.addAdmin(context.Background(), 16, 10); err != nil {
		t.Fatal(err)
	}
	application.setLang(16, "en")
	application.handleCallback(lastfmCallback(16, noticeConfirmCallback+key+":go"))
	if calls := telegram.snapshot(); len(calls) != 1 || calls[0].chatID != "16" || calls[0].text != locale.Text("action_unavailable", "en") {
		t.Fatalf("another admin must be refused: %#v", calls)
	}
	application.handleCallback(lastfmCallback(10, noticeConfirmCallback+key+":no"))
	if calls := telegram.snapshot(); len(calls) != 1 || calls[0].method != "editMessageText" || calls[0].text != locale.Text("notice_cancelled", "en") {
		t.Fatalf("the author must be able to cancel: %#v", calls)
	}
	application.handleCallback(lastfmCallback(10, noticeConfirmCallback+key+":go"))
	if calls := telegram.snapshot(); len(calls) != 1 || calls[0].text != locale.Text("action_unavailable", "en") {
		t.Fatalf("a cancelled notice must not be sent: %#v", calls)
	}
}

func TestBroadcastPreviewsConfirmsAndReports(t *testing.T) {
	application, state, telegram := newNoticeTestApp(t)
	text := "/msgall 🎉 Новое: *жирный*"
	message := lastfmCommand(10, text)
	// "Новое" is bold: it starts after "/msgall 🎉 " — 8 + 3 UTF-16 units, the emoji takes two.
	message.Entities = append(message.Entities, tgbotapi.MessageEntity{Type: "bold", Offset: 11, Length: 5})
	application.handleMessage(message)
	calls := telegram.snapshot()
	if len(calls) != 3 || calls[0].text != locale.Text("notice_preview", "en") || calls[1].text != "🎉 Новое: *жирный*" || calls[1].markup != "" {
		t.Fatalf("preview calls = %#v", calls)
	}
	var entities []tgbotapi.MessageEntity
	if err := json.Unmarshal([]byte(calls[1].entities), &entities); err != nil || !reflect.DeepEqual(entities, []tgbotapi.MessageEntity{{Type: "bold", Offset: 3, Length: 5}}) {
		t.Fatalf("preview entities = %s, %v", calls[1].entities, err)
	}
	// 11, 14 and 15 get it; the sender, muted 12 do not.
	if want := locale.Text("notice_confirm", "en", "count", "3", "muted", "1"); calls[2].text != want {
		t.Fatalf("confirmation = %q, want %q", calls[2].text, want)
	}
	previewEntities := calls[1].entities
	key := between(calls[2].markup, `"`+noticeConfirmCallback, `:go"`)
	if key == "" || !strings.Contains(calls[2].markup, noticeConfirmCallback+key+":no") {
		t.Fatalf("confirmation keyboard = %s", calls[2].markup)
	}

	application.handleCallback(lastfmCallback(10, noticeConfirmCallback+key+":go"))
	report := locale.Text("notice_report", "en", "delivered", "2", "total", "3", "unreachable", "1", "failed", "0", "skipped", "0", "verification", "0", "unprocessed", "0")
	calls = telegram.waitFor(t, func(call noticeCall) bool { return strings.Contains(call.text, report) })
	delivered := map[string]noticeCall{}
	for _, call := range calls {
		if call.method == "sendMessage" && call.text == "🎉 Новое: *жирный*" {
			delivered[call.chatID] = call
		}
	}
	if len(delivered) != 3 {
		t.Fatalf("notice recipients = %#v", calls)
	}
	for chatID, lang := range map[string]string{"11": "en", "14": "en", "15": "ru"} {
		call, ok := delivered[chatID]
		if !ok || call.entities != previewEntities || !strings.Contains(call.markup, `"`+notifyCallback+chatID+`:off:n"`) || !strings.Contains(call.markup, locale.Text("btn_notify_off", lang)) {
			t.Fatalf("notice for %s = %#v", chatID, call)
		}
	}
	last := calls[len(calls)-1]
	if last.method != "editMessageText" || last.chatID != "10" || !strings.HasPrefix(last.text, locale.Text("notice_done_title", "en")) {
		t.Fatalf("final report = %#v", last)
	}
	records, err := state.auditLog(context.Background(), 5)
	if err != nil || len(records) == 0 || records[0].Action != "msgall" || records[0].Details != "3: 🎉 Новое: *жирный*" {
		t.Fatalf("audit = %#v, %v", records, err)
	}
	application.mu.Lock()
	busy := application.broadcasting
	application.mu.Unlock()
	if busy {
		t.Fatal("a finished broadcast must release the lock")
	}
}

func TestBroadcastCopiesARepliedMessage(t *testing.T) {
	application, _, telegram := newNoticeTestApp(t)
	message := lastfmCommand(10, "/msgall")
	message.ReplyToMessage = &tgbotapi.Message{MessageID: 42}
	application.handleMessage(message)
	calls := telegram.snapshot()
	if len(calls) != 3 || calls[1].method != "copyMessage" || calls[1].chatID != "10" || calls[1].fromChat != "10" || calls[1].messageID != "42" {
		t.Fatalf("a reply must be previewed as a copy: %#v", calls)
	}
	key := between(calls[2].markup, `"`+noticeConfirmCallback, `:go"`)
	application.handleCallback(lastfmCallback(10, noticeConfirmCallback+key+":go"))
	calls = telegram.waitFor(t, func(call noticeCall) bool {
		return strings.HasPrefix(call.text, locale.Text("notice_done_title", "en"))
	})
	copies := 0
	for _, call := range calls {
		if call.method == "copyMessage" && call.messageID == "42" && strings.Contains(call.markup, notifyCallback+call.chatID+":off:n") {
			copies++
		}
	}
	if copies != 3 {
		t.Fatalf("copies = %d: %#v", copies, calls)
	}

	application.handleMessage(lastfmCommand(10, "/msgall"))
	if calls := telegram.snapshot(); len(calls) != 1 || !strings.Contains(calls[0].text, "/msgall &lt;текст&gt;") {
		t.Fatalf("without text or a reply /msgall must explain itself: %#v", calls)
	}
}

func TestDirectNoticeRespectsMuteAndReportsDelivery(t *testing.T) {
	application, state, telegram := newNoticeTestApp(t)
	application.handleMessage(lastfmCommand(10, "/msg 15 привет"))
	calls := telegram.snapshot()
	if len(calls) != 2 || calls[0].chatID != "15" || calls[0].text != "привет" || !strings.Contains(calls[0].markup, `"ntf:15:off:n"`) || !strings.Contains(calls[0].markup, locale.Text("btn_notify_off", "ru")) {
		t.Fatalf("direct notice = %#v", calls)
	}
	if calls[1].chatID != "10" || calls[1].text != locale.Text("notice_sent_one", "en", "id", "15") {
		t.Fatalf("the admin must learn it was sent: %#v", calls)
	}
	records, err := state.auditLog(context.Background(), 5)
	if err != nil || len(records) == 0 || records[0].Action != "msg" || records[0].TargetID != 15 || records[0].Details != "привет" {
		t.Fatalf("audit = %#v, %v", records, err)
	}

	for text, want := range map[string]string{
		"/msg 12 hi": locale.Text("notice_inactive_one", "en", "id", "12"),
		"/msg 14 hi": locale.Text("notice_unreachable_one", "en", "id", "14"),
		"/msg 15":    locale.Text("admin_usage", "en", "usage", "/msg &lt;tg_id&gt; &lt;текст&gt; — или ответом на сообщение"),
		"/msg x hi":  locale.Text("admin_usage", "en", "usage", "/msg &lt;tg_id&gt; &lt;текст&gt; — или ответом на сообщение"),
	} {
		application.handleMessage(lastfmCommand(10, text))
		calls := telegram.snapshot()
		if len(calls) == 0 || calls[len(calls)-1].chatID != "10" || calls[len(calls)-1].text != want {
			t.Errorf("%s: %#v, want %q", text, calls, want)
		}
		for _, call := range calls {
			if call.chatID == "12" {
				t.Errorf("%s: a muted user got the notice", text)
			}
		}
	}
}

func TestNotifyCommandAndButtonToggleNotices(t *testing.T) {
	application, state, telegram := newNoticeTestApp(t)
	ctx := context.Background()
	application.handleMessage(lastfmCommand(11, "/notify"))
	calls := telegram.snapshot()
	if len(calls) != 1 || calls[0].text != locale.Text("notify_status_on", "en") || !strings.Contains(calls[0].markup, `"ntf:11:off"`) {
		t.Fatalf("/notify = %#v", calls)
	}
	application.handleMessage(lastfmCommand(11, "/notify off"))
	if calls := telegram.snapshot(); len(calls) != 1 || calls[0].text != locale.Text("notify_status_off", "en") || !state.notificationsOff(ctx, 11) {
		t.Fatalf("/notify off = %#v", calls)
	}
	application.handleMessage(lastfmCommand(11, "/notify вкл"))
	if telegram.snapshot(); state.notificationsOff(ctx, 11) {
		t.Fatal("/notify вкл must unmute")
	}

	application.handleCallback(lastfmCallback(12, "ntf:11:off:n"))
	if calls := telegram.snapshot(); len(calls) != 0 || state.notificationsOff(ctx, 11) {
		t.Fatalf("another user must not flip the switch: %#v", calls)
	}
	application.handleCallback(lastfmCallback(11, "ntf:11:off:n"))
	calls = telegram.snapshot()
	if len(calls) != 1 || calls[0].method != "editMessageReplyMarkup" || !strings.Contains(calls[0].markup, `"ntf:11:on:n"`) || !state.notificationsOff(ctx, 11) {
		t.Fatalf("the button under a notice must only swap itself: %#v", calls)
	}
	application.handleCallback(lastfmCallback(11, "ntf:11:on"))
	calls = telegram.snapshot()
	if len(calls) != 1 || calls[0].method != "editMessageText" || calls[0].text != locale.Text("notify_status_on", "en") || state.notificationsOff(ctx, 11) {
		t.Fatalf("the menu button must rewrite the status: %#v", calls)
	}
}

func TestNoticeBodyKeepsItsFormatting(t *testing.T) {
	for _, test := range []struct {
		text string
		skip int
		want int
	}{
		{"/msgall hello", 0, 8},
		{"/msgall   hello world", 0, 10},
		{"/msgall@bot\nhello", 0, 12},
		{"/msg 42 hello", 1, 8},
		{"/msg  42\n\nhello", 1, 10},
		{"/msg 42", 1, 7},
		{"/msgall", 0, 7},
	} {
		if got := commandPrefixEnd(test.text, test.skip); got != test.want {
			t.Errorf("commandPrefixEnd(%q, %d) = %d, want %d", test.text, test.skip, got, test.want)
		}
	}
	if got := utf16Len("a🎉я"); got != 4 {
		t.Errorf("utf16Len = %d", got)
	}
	entities := []tgbotapi.MessageEntity{
		{Type: "bot_command", Offset: 0, Length: 7},
		{Type: "bold", Offset: 8, Length: 5},
		{Type: "italic", Offset: 5, Length: 6},
		{Type: "underline", Offset: 12, Length: 10},
		{Type: "custom_emoji", Offset: 9, Length: 2},
	}
	want := []tgbotapi.MessageEntity{{Type: "bold", Offset: 0, Length: 5}, {Type: "italic", Offset: 0, Length: 3}, {Type: "underline", Offset: 4, Length: 4}}
	if got := shiftEntities(entities, 8, 8); !reflect.DeepEqual(got, want) {
		t.Errorf("shiftEntities = %#v", got)
	}
}

func TestBroadcastConsentAfterSnapshot(t *testing.T) {
	a, state, tg := newNoticeTestApp(t)
	recipients, _, err := state.noticeRecipients(a.ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	a.handleCallback(lastfmCallback(11, "ntf:11:off:n"))
	a.handleCallback(lastfmCallback(12, "ntf:12:on:n"))
	tg.snapshot()
	if !state.notificationsOff(a.ctx, 11) || state.notificationsOff(a.ctx, 12) {
		t.Fatal("callbacks did not change subscriptions")
	}
	a.runBroadcast(notice{Text: "news"}, 10, nil, recipients, "en")
	calls := tg.snapshot()
	var ids []string
	for _, c := range calls {
		if c.text == "news" {
			ids = append(ids, c.chatID)
		}
	}
	if strings.Join(ids, ",") != "14,15" {
		t.Fatalf("broadcast attempts = %v, want only 14 and 15", ids)
	}
}

func TestBroadcastConsentMixedReport(t *testing.T) {
	for lang, want := range map[string]string{
		"ru": "доставлено: 1 из 6\nзаблокировали бота или недоступны: 1\nошибок доставки: 1\nпропущено (отписка или нет профиля): 2\nне удалось проверить подписку: 1\nне обработано: 0",
		"en": "delivered: 1 of 6\nblocked the bot or unreachable: 1\ndelivery errors: 1\nskipped (muted or missing profile): 2\nconsent checks failed: 1\nnot processed: 0",
	} {
		t.Run(lang, func(t *testing.T) {
			a, state, tg := newNoticeTestApp(t)
			for _, id := range []int64{16, 17, 18} {
				a.setLang(id, lang)
			}
			recipients, _, err := state.noticeRecipients(a.ctx, 10)
			if err != nil {
				t.Fatal(err)
			}
			// One lost profile, one scan failure, one voluntary opt-out.
			if _, err := state.db.Exec(`DELETE FROM users WHERE user_id=11;
UPDATE users SET notifications_off='invalid' WHERE user_id=16;
UPDATE users SET notifications_off=1 WHERE user_id=17`); err != nil {
				t.Fatal(err)
			}
			tg.onSend = func(id string, w http.ResponseWriter) bool {
				if id != "18" {
					return false
				}
				fmt.Fprint(w, `{"ok":true,"result":`) // ambiguous response: never retry
				return true
			}
			a.runBroadcast(notice{FromChat: 10, MessageID: 42}, 10, nil, recipients, lang)
			calls := tg.snapshot()
			if len(calls) != 4 || calls[0].chatID != "14" || calls[1].chatID != "15" || calls[2].chatID != "18" || calls[3].chatID != "10" || calls[3].text != locale.Text("notice_done_title", lang)+"\n"+want {
				t.Fatalf("calls = %+v", calls)
			}
			var count int
			if err := state.db.QueryRow(`SELECT count(*) FROM users WHERE user_id=11`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("deleted profile count = %d, %v", count, err)
			}
		})
	}
}

func TestBroadcastConsentDuringWait(t *testing.T) {
	for _, scenario := range []string{"blocked send", "pacing", "retry opt-out", "retry missing", "retry read error", "retry subscribed", "retry shutdown", "pacing shutdown"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, state, tg := newNoticeTestApp(t)
				ctx, cancel := context.WithCancel(a.ctx)
				defer cancel()
				a.ctx = ctx
				a.bot.Client = telegram.RetryClient{HTTPClient: a.bot.Client, Shutdown: ctx.Done()}
				recipients, _, err := state.noticeRecipients(ctx, 10)
				if err != nil {
					t.Fatal(err)
				}
				recipients = recipients[:2] // 11 followed by 14
				retry := strings.HasPrefix(scenario, "retry")
				if retry {
					recipients = recipients[:1]
				}
				release := make(chan struct{})
				attempts := 0
				tg.onSend = func(id string, w http.ResponseWriter) bool {
					if id == "10" {
						return false
					}
					attempts++
					if attempts == 1 {
						if scenario == "blocked send" {
							<-release
						}
						if retry {
							w.WriteHeader(http.StatusTooManyRequests)
							fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":60}}`)
							return true
						}
					}
					return false
				}
				start := time.Now()
				done := make(chan struct{})
				a.beginBroadcast()
				go func() {
					defer close(done)
					a.runBroadcast(notice{Text: "news"}, 10, nil, recipients, "en")
				}()
				synctest.Wait() // paused in handler, ticker wait or retry timer
				if first := tg.snapshot(); len(first) != 1 || first[0].chatID != "11" || time.Since(start) != 0 {
					t.Fatalf("unexpected first attempt: %+v at %v", first, time.Since(start))
				}
				shutdown := strings.HasSuffix(scenario, "shutdown")
				switch {
				case shutdown:
					cancel()
				case scenario == "retry missing":
					if _, err := state.db.Exec(`DELETE FROM users WHERE user_id=11`); err != nil {
						t.Fatal(err)
					}
				case scenario == "retry read error":
					state.Close()
				case scenario != "retry subscribed":
					if err := state.setNotificationsOff(ctx, recipients[len(recipients)-1].UserID, true); err != nil {
						t.Fatal(err)
					}
				}
				close(release)
				<-done
				calls := tg.snapshot()
				report := calls[len(calls)-1].text
				if a.broadcasting {
					t.Fatal("broadcast still busy")
				}
				switch {
				case shutdown:
					if time.Since(start) != 0 || attempts != 1 || !strings.HasPrefix(report, locale.Text("notice_stopped_title", "en")) || !strings.Contains(report, "not processed: 1") {
						t.Fatalf("shutdown at %v: %+v", time.Since(start), calls)
					}
				case scenario == "retry read error":
					if time.Since(start) != time.Minute || attempts != 1 || !strings.Contains(report, "consent checks failed: 1\nnot processed: 0") {
						t.Fatalf("verification at %v: %+v", time.Since(start), calls)
					}
				case scenario == "retry subscribed":
					if time.Since(start) != time.Minute || attempts != 2 || !strings.Contains(report, "delivered: 1 of 1") {
						t.Fatalf("retry at %v: %+v", time.Since(start), calls)
					}
				default:
					if attempts != 1 || !strings.Contains(report, "skipped (muted or missing profile): 1") || retry && time.Since(start) != time.Minute {
						t.Fatalf("opt-out at %v: %+v", time.Since(start), calls)
					}
				}
			})
		})
	}
}

func TestBroadcastConsentReadError(t *testing.T) {
	a, state, tg := newNoticeTestApp(t)
	recipients, _, err := state.noticeRecipients(a.ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	state.Close()
	a.runBroadcast(notice{Text: "news"}, 10, nil, recipients[:1], "en")
	calls := tg.snapshot()
	if len(calls) != 1 || calls[0].chatID != "10" || !strings.Contains(calls[0].text, "skipped (muted or missing profile): 0\nconsent checks failed: 1\nnot processed: 0") {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestBroadcastCancellationAfterConsent(t *testing.T) {
	a, _, tg := newNoticeTestApp(t)
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	_, err := telegram.SendChecked(ctx, a.bot, tgbotapi.NewMessage(11, "news"), func() error {
		cancel()
		return nil
	})
	if calls := tg.snapshot(); err != context.Canceled || len(calls) != 0 {
		t.Fatalf("err = %v, calls = %+v", err, calls)
	}
}

func TestBroadcastShutdownDuringConsent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, state, tg := newNoticeTestApp(t)
		ctx, cancel := context.WithCancel(a.ctx)
		defer cancel()
		a.ctx = ctx
		state.db.SetMaxOpenConns(1)
		conn, err := state.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		before := state.db.Stats().WaitCount
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.runBroadcast(notice{Text: "news"}, 10, nil, []noticeRecipient{{UserID: 11}}, "en")
		}()
		synctest.Wait()
		if state.db.Stats().WaitCount != before+1 {
			t.Fatal("consent lookup did not wait for the connection")
		}
		cancel()
		<-done
		if calls := tg.snapshot(); len(calls) != 1 || calls[0].chatID != "10" || !strings.Contains(calls[0].text, "consent checks failed: 0\nnot processed: 1") {
			t.Fatalf("calls = %+v", calls)
		}
	})
}

func TestBroadcastTerminalOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		ids                                     []int64
		response                                string
		shutdown                                bool
		delivered, failed, skipped, unprocessed int
	}{
		{"empty", nil, "", false, 0, 0, 0, 0},
		{"all skipped", []int64{12, 99}, "", false, 0, 0, 2, 0},
		{"no confirmation", []int64{11}, `{"ok":true,"result":null}`, false, 0, 1, 0, 0},
		{"in flight shutdown", []int64{11}, `{"ok":true,`, true, 0, 0, 0, 1},
		{"confirmed at shutdown", []int64{11, 15}, `{"ok":true,"result":{"message_id":7}}`, true, 1, 0, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, tg := newNoticeTestApp(t)
			ctx, cancel := context.WithCancel(a.ctx)
			defer cancel()
			a.ctx = ctx
			tg.onSend = func(id string, w http.ResponseWriter) bool {
				if id == "10" {
					return false
				}
				fmt.Fprint(w, tc.response)
				if tc.shutdown {
					cancel()
				}
				return true
			}
			var recipients []noticeRecipient
			for _, id := range tc.ids {
				recipients = append(recipients, noticeRecipient{UserID: id})
			}
			a.runBroadcast(notice{FromChat: 10, MessageID: 42}, 10, nil, recipients, "en")
			title := "notice_done_title"
			if tc.unprocessed > 0 {
				title = "notice_stopped_title"
			}
			want := locale.Text(title, "en") + "\n" + locale.Text("notice_report", "en",
				"total", fmt.Sprint(len(tc.ids)), "delivered", fmt.Sprint(tc.delivered),
				"failed", fmt.Sprint(tc.failed), "unreachable", "0", "skipped", fmt.Sprint(tc.skipped),
				"verification", "0", "unprocessed", fmt.Sprint(tc.unprocessed))
			calls := tg.snapshot()
			wantCalls := 1 // final report
			if tc.response != "" {
				wantCalls++
			}
			if len(calls) != wantCalls || calls[len(calls)-1].text != want {
				t.Fatalf("calls = %+v, want %q", calls, want)
			}
		})
	}
}
