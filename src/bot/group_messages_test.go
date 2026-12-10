package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"musicbot/src/internal/locale"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type sentMessage struct {
	chatID string
	text   string
	markup string
}

// newMessageTestApp builds an app whose Telegram API and yt-dlp are fakes: the API fake
// records every sent message, the yt-dlp fake answers probes with one track's metadata and
// appends every ytsearch query to a log file. getMe reports the bot identity used below.
func newMessageTestApp(t *testing.T, rateLimit int) (*app, func() []sentMessage, func() []string) {
	t.Helper()
	queriesPath := filepath.Join(t.TempDir(), "queries.log")
	script := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
	case "$arg" in
	ytsearch*) printf '%%s\n' "$arg" >> %q ;;
	esac
done
printf '%%s' '{"id":"11","title":"Track","uploader":"Artist","duration":180,"extractor":"youtube"}'
`, queriesPath)
	bin := filepath.Join(t.TempDir(), "fake-yt-dlp")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var messages []sentMessage
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		switch filepath.Base(r.URL.Path) {
		case "getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":42,"is_bot":true,"first_name":"bot","username":"testbot"}}`)
			return
		case "sendMessage", "editMessageText":
			mu.Lock()
			messages = append(messages, sentMessage{chatID: r.FormValue("chat_id"), text: r.FormValue("text"), markup: r.FormValue("reply_markup")})
			mu.Unlock()
		}
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":-20,"type":"group"},"text":"x"}}`)
	})
	bot, err := tgbotapi.NewBotAPIWithClient("token", "https://telegram.test/bot%s/%s", handlerClient{handler: handler})
	if err != nil {
		t.Fatal(err)
	}
	dl := &downloader{downloadDir: t.TempDir(), bin: bin, maxFileSize: maxFileSize, maxPlaylistTracks: 75}
	cfg := config{DownloadWorkers: 1, DownloadQueueSize: 1, LookupWorkers: 1, LookupQueueSize: 1, RateLimit: rateLimit, RateWindow: time.Minute, CacheTTL: time.Hour, MaxPlaylistTracks: 75, MaxFileSize: maxFileSize}
	app := newAppWithServices(context.Background(), bot, dl, nil, cfg)
	snapshot := func() []sentMessage {
		mu.Lock()
		defer mu.Unlock()
		out := append([]sentMessage(nil), messages...)
		messages = nil
		return out
	}
	queries := func() []string {
		data, err := os.ReadFile(queriesPath)
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	return app, snapshot, queries
}

// mentionEntity builds the Telegram entity Telegram would report for a mention inside text:
// its offset counts UTF-16 code units, which utf16Len measures the same way.
func mentionEntity(text, mention string) tgbotapi.MessageEntity {
	index := strings.Index(text, mention)
	if index < 0 {
		panic("mention is not part of the text")
	}
	return tgbotapi.MessageEntity{Type: "mention", Offset: utf16Len(text[:index]), Length: utf16Len(mention)}
}

func groupMessage(text string, entities []tgbotapi.MessageEntity, replyTo *tgbotapi.Message) *tgbotapi.Message {
	return &tgbotapi.Message{Text: text, Entities: entities, ReplyToMessage: replyTo, From: &tgbotapi.User{ID: 10, UserName: "user"}, Chat: &tgbotapi.Chat{ID: -20, Type: "group"}}
}

func TestGroupMessagesStaySilentUnlessAddressed(t *testing.T) {
	searching := locale.Text("searching", "en")
	botReplyTo := &tgbotapi.Message{From: &tgbotapi.User{ID: 42, UserName: "testbot", IsBot: true}}
	userReplyTo := &tgbotapi.Message{From: &tgbotapi.User{ID: 7, UserName: "someone"}}
	unicodeText := "🎵🎶 @testbot daft punk"
	cases := []struct {
		name       string
		chatType   string
		message    *tgbotapi.Message
		wantTexts  []string // texts that must appear among the responses
		wantQuery  string   // ytsearch query handed to the downloader, "" for none
		wantFormat bool     // a download keyboard must be offered
	}{
		{
			name:     "ordinary text is ignored",
			chatType: "group",
			message:  groupMessage("what song is this", nil, nil),
		},
		{
			name:     "supergroup ordinary text is ignored",
			chatType: "supergroup",
			message:  groupMessage("what song is this", nil, nil),
		},
		{
			name:     "mention of another bot is ignored",
			chatType: "group",
			message:  groupMessage("hey @otherbot find daft punk", []tgbotapi.MessageEntity{mentionEntity("hey @otherbot find daft punk", "@otherbot")}, nil),
		},
		{
			name:     "reply to another user is ignored",
			chatType: "group",
			message:  groupMessage("find daft punk", nil, userReplyTo),
		},
		{
			name:     "bare bot mention without a query is ignored",
			chatType: "group",
			message:  groupMessage("@testbot", []tgbotapi.MessageEntity{mentionEntity("@testbot", "@testbot")}, nil),
		},
		{
			name:      "bot mention triggers a search without the mention",
			chatType:  "group",
			message:   groupMessage("@testbot daft punk", []tgbotapi.MessageEntity{mentionEntity("@testbot daft punk", "@testbot")}, nil),
			wantTexts: []string{searching},
			wantQuery: "daft punk",
		},
		{
			name:      "supergroup bot mention triggers a search",
			chatType:  "supergroup",
			message:   groupMessage("@testbot daft punk", []tgbotapi.MessageEntity{mentionEntity("@testbot daft punk", "@testbot")}, nil),
			wantTexts: []string{searching},
			wantQuery: "daft punk",
		},
		{
			name:      "reply to the bot triggers a search",
			chatType:  "supergroup",
			message:   groupMessage("daft punk", nil, botReplyTo),
			wantTexts: []string{searching},
			wantQuery: "daft punk",
		},
		{
			name:      "unicode before the mention does not break the query",
			chatType:  "supergroup",
			message:   groupMessage(unicodeText, []tgbotapi.MessageEntity{mentionEntity(unicodeText, "@testbot")}, nil),
			wantTexts: []string{searching},
			wantQuery: "🎵🎶 daft punk",
		},
		{
			name:      "cyrillic before the mention does not break the query",
			chatType:  "group",
			message:   groupMessage("привет @testbot daft punk", []tgbotapi.MessageEntity{mentionEntity("привет @testbot daft punk", "@testbot")}, nil),
			wantTexts: []string{searching},
			wantQuery: "привет daft punk",
		},
		{
			name:       "group URL without a mention is processed",
			chatType:   "group",
			message:    groupMessage("https://youtu.be/11", nil, nil),
			wantFormat: true,
		},
		{
			name:       "supergroup URL next to a mention is processed",
			chatType:   "supergroup",
			message:    groupMessage("https://youtu.be/11 @testbot", []tgbotapi.MessageEntity{mentionEntity("https://youtu.be/11 @testbot", "@testbot")}, nil),
			wantFormat: true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			app, snapshot, queries := newMessageTestApp(t, 5)
			app.setLang(10, "en")
			tt.message.Chat.Type = tt.chatType

			app.handleMessage(tt.message)

			sent := snapshot()
			if len(sent) == 0 {
				if len(tt.wantTexts) > 0 || tt.wantFormat {
					t.Fatalf("expected a response, the bot stayed silent")
				}
				if got := queries(); len(got) != 0 {
					t.Fatalf("ignored message must not search, got %q", got)
				}
				return
			}
			for _, m := range sent {
				if m.chatID != "-20" {
					t.Fatalf("response left the group chat: %#v", sent)
				}
			}
			for _, want := range tt.wantTexts {
				found := false
				for _, m := range sent {
					if strings.Contains(m.text, want) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("responses lack %q: %#v", want, sent)
				}
			}
			keyboard := false
			for _, m := range sent {
				if strings.Contains(m.markup, `"dl:`) {
					keyboard = true
				}
			}
			if keyboard != tt.wantFormat {
				t.Fatalf("download keyboard=%v, want %v: %#v", keyboard, tt.wantFormat, sent)
			}
			got := queries()
			if tt.wantQuery == "" {
				if len(got) != 0 {
					t.Fatalf("unexpected searches: %q", got)
				}
				return
			}
			if len(got) == 0 || got[0] != "ytsearch5:"+tt.wantQuery {
				t.Fatalf("search query=%q, want %q", got, "ytsearch5:"+tt.wantQuery)
			}
		})
	}
}

// TestGroupChatterSpendsNoRateLimit proves that unanswered group messages leave the limiter
// untouched: with two tokens left, three unrelated messages must not block a real link.
func TestGroupChatterSpendsNoRateLimit(t *testing.T) {
	app, snapshot, _ := newMessageTestApp(t, 2)
	app.setLang(10, "en")
	chatter := []*tgbotapi.Message{
		groupMessage("hello everyone", nil, nil),
		groupMessage("hey @otherbot listen to this", []tgbotapi.MessageEntity{mentionEntity("hey @otherbot listen to this", "@otherbot")}, nil),
		groupMessage("@testbot", []tgbotapi.MessageEntity{mentionEntity("@testbot", "@testbot")}, nil),
	}
	for _, message := range chatter {
		app.handleMessage(message)
		if sent := snapshot(); len(sent) != 0 {
			t.Fatalf("message %q must stay unanswered: %#v", message.Text, sent)
		}
	}

	app.handleMessage(groupMessage("https://youtu.be/11", nil, nil))

	sent := snapshot()
	if len(sent) == 0 {
		t.Fatal("the URL after unrelated chatter was not processed")
	}
	keyboard, rateLimited := false, false
	for _, m := range sent {
		if strings.Contains(m.markup, `"dl:`) {
			keyboard = true
		}
		if strings.Contains(m.text, "too many requests") {
			rateLimited = true
		}
	}
	if rateLimited || !keyboard {
		t.Fatalf("URL must be processed without a rate limit: keyboard=%v rateLimited=%v %#v", keyboard, rateLimited, sent)
	}
}

// TestPrivateTextSearchUnchanged pins the private-chat search path: plain text still runs a
// search with the full message as the query.
func TestPrivateTextSearchUnchanged(t *testing.T) {
	app, snapshot, queries := newMessageTestApp(t, 5)
	app.setLang(10, "en")

	app.handleMessage(&tgbotapi.Message{Text: "daft punk", From: &tgbotapi.User{ID: 10}, Chat: &tgbotapi.Chat{ID: 10, Type: "private"}})

	sent := snapshot()
	if len(sent) == 0 || sent[0].text != locale.Text("searching", "en") || sent[0].chatID != "10" {
		t.Fatalf("private search status missing: %#v", sent)
	}
	if got := queries(); len(got) != 1 || got[0] != "ytsearch5:daft punk" {
		t.Fatalf("private search query=%q, want %q", got, "ytsearch5:daft punk")
	}
}

func TestGroupSearchQueryExtraction(t *testing.T) {
	bot := &tgbotapi.BotAPI{Self: tgbotapi.User{ID: 42, UserName: "testbot"}}
	unicodeText := "🎵🎶 @testbot daft punk"
	cases := []struct {
		name      string
		app       *app
		message   *tgbotapi.Message
		wantQuery string
		wantOK    bool
	}{
		{
			name:      "reply to the bot addresses it",
			app:       &app{bot: bot},
			message:   groupMessage("find this", nil, &tgbotapi.Message{From: &tgbotapi.User{ID: 42, IsBot: true}}),
			wantQuery: "find this", wantOK: true,
		},
		{
			name:    "reply to another user does not",
			app:     &app{bot: bot},
			message: groupMessage("find this", nil, &tgbotapi.Message{From: &tgbotapi.User{ID: 7}}),
		},
		{
			name:      "mention of the bot is removed from the query",
			app:       &app{bot: bot},
			message:   groupMessage("@testbot find this", []tgbotapi.MessageEntity{mentionEntity("@testbot find this", "@testbot")}, nil),
			wantQuery: "find this", wantOK: true,
		},
		{
			name:      "mention after astral characters keeps the bytes aligned",
			app:       &app{bot: bot},
			message:   groupMessage(unicodeText, []tgbotapi.MessageEntity{mentionEntity(unicodeText, "@testbot")}, nil),
			wantQuery: "🎵🎶 daft punk", wantOK: true,
		},
		{
			name:      "mention is matched case-insensitively",
			app:       &app{bot: bot},
			message:   groupMessage("@TestBot find this", []tgbotapi.MessageEntity{{Type: "mention", Offset: 0, Length: 8}}, nil),
			wantQuery: "find this", wantOK: true,
		},
		{
			name:    "mention of another bot does not address this bot",
			app:     &app{bot: bot},
			message: groupMessage("@otherbot find this", []tgbotapi.MessageEntity{mentionEntity("@otherbot find this", "@otherbot")}, nil),
		},
		{
			name:    "mention without an entity is not trusted",
			app:     &app{bot: bot},
			message: groupMessage("@testbot find this", nil, nil),
		},
		{
			name:    "entity beyond the text is ignored",
			app:     &app{bot: bot},
			message: groupMessage("plain text", []tgbotapi.MessageEntity{{Type: "mention", Offset: 3, Length: 8}}, nil),
		},
		{
			name:    "unknown bot identity never matches",
			app:     &app{},
			message: groupMessage("@testbot find this", []tgbotapi.MessageEntity{mentionEntity("@testbot find this", "@testbot")}, nil),
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			query, ok := tt.app.groupSearchQuery(tt.message)
			if ok != tt.wantOK || query != tt.wantQuery {
				t.Fatalf("groupSearchQuery() = %q, %v, want %q, %v", query, ok, tt.wantQuery, tt.wantOK)
			}
		})
	}
}
