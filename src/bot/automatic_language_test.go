package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestTelegramLanguage(t *testing.T) {
	for _, c := range []struct{ tag, last, want string }{
		{"ru-RU", "", "ru"}, {" EN-us ", "", "en"}, {"ru_RU", "", "ru"}, {"de", "ru", "en"},
		{"", "ru", "ru"}, {"", "", "en"}, {"enochian", "ru", "en"},
	} {
		if got := telegramLanguage(c.tag, c.last); got != c.want {
			t.Errorf("%q, %q: got %q; want %q", c.tag, c.last, got, c.want)
		}
	}
}

func TestAutomaticLanguageAndManualOverride(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = old.Exec(`CREATE TABLE users(user_id INTEGER PRIMARY KEY,language TEXT NOT NULL,updated_at INTEGER NOT NULL); INSERT INTO users VALUES(42,'ru',0)`); err != nil {
		t.Fatal(err)
	}
	if err = old.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	app := newAppWithServices(ctx, nil, nil, state, config{})
	legacy := &tgbotapi.User{ID: 42, LanguageCode: "en"}
	if got := app.observeLanguage(legacy, true, true); got != "ru" {
		t.Fatalf("legacy choice lost: %q", got)
	}
	user := &tgbotapi.User{ID: 43, LanguageCode: "ru-RU"}
	if got := app.observeLanguage(user, true, true); got != "ru" {
		t.Fatalf("first locale: %q", got)
	}
	user.LanguageCode = "en-US"
	if got := app.inlineLang(user); got != "en" {
		t.Fatalf("changed Telegram language: %q", got)
	}
	user.LanguageCode = ""
	reopened := newAppWithServices(ctx, nil, nil, state, config{})
	if got := reopened.observeLanguage(user, true, true); got != "en" {
		t.Fatalf("missing tag should keep saved language: %q", got)
	}
	reopened.setLang(user.ID, "ru")
	user.LanguageCode = "en"
	if got := reopened.observeLanguage(user, true, true); got != "ru" {
		t.Fatalf("manual override lost: %q", got)
	}
	if got := reopened.useTelegramLanguage(user); got != "en" {
		t.Fatalf("restore automatic: %q", got)
	}
	if p, ok := state.languagePreference(ctx, user.ID); !ok || !p.automatic || p.lang != "en" {
		t.Fatalf("automatic preference not persisted: %+v", p)
	}
	inlineOnly := &tgbotapi.User{ID: 44, LanguageCode: "ru"}
	if got := reopened.inlineLang(inlineOnly); got != "ru" {
		t.Fatalf("inline locale: %q", got)
	}
	if _, ok := state.language(ctx, inlineOnly.ID); ok {
		t.Fatal("inline-only user was registered for private broadcasts")
	}
}

func TestFirstStartAndLanguageMenu(t *testing.T) {
	var text, markup string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch filepath.Base(r.URL.Path) {
		case "getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot","username":"language_bot"}}`)
		case "sendMessage":
			_ = r.ParseForm()
			text, markup = r.FormValue("text"), r.FormValue("reply_markup")
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":42,"type":"private"}}}`)
		default:
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		}
	})
	bot, err := tgbotapi.NewBotAPIWithClient("token", "https://telegram.test/bot%s/%s", handlerClient{handler: handler})
	if err != nil {
		t.Fatal(err)
	}
	a := newApp(context.Background(), bot, nil)
	msg := &tgbotapi.Message{From: &tgbotapi.User{ID: 42, LanguageCode: "en-GB"}, Chat: &tgbotapi.Chat{ID: 42, Type: "private"}}
	send := func(command string) {
		msg.Text = command
		msg.Entities = []tgbotapi.MessageEntity{{Type: "bot_command", Length: len(command)}}
		a.handleMessage(msg)
	}
	send("/start")
	if !strings.Contains(text, "hi! i'm") || strings.Contains(markup, "setlang:") {
		t.Fatalf("first start text=%q markup=%q", text, markup)
	}
	send("/language")
	for _, action := range []string{"setlang:ru", "setlang:en", "setlang:auto"} {
		if !strings.Contains(markup, action) {
			t.Fatalf("missing %s in %q", action, markup)
		}
	}
}
