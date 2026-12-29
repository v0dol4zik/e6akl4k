package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"musicbot/src/internal/locale"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestUserGuidesExplainNewFeatures(t *testing.T) {
	bot := &tgbotapi.BotAPI{Self: tgbotapi.User{UserName: "music_test_bot"}}
	app := &app{bot: bot}
	for _, lang := range locale.Order {
		welcome := app.guideText("welcome", lang)
		help := aHelpSectionsText(t, app, lang)
		if !strings.Contains(welcome, "@music_test_bot") || !strings.Contains(help, "@music_test_bot") {
			t.Errorf("%s guide does not contain the actual bot username", lang)
		}
		for _, feature := range []string{"Daft Punk", "YouTube", "Newgrounds", "Spotify", "ZIP", "MP3", "/settings", "Shazam"} {
			if !strings.Contains(help, feature) {
				t.Errorf("%s help does not explain %q", lang, feature)
			}
		}
		if strings.Contains(welcome, "{username}") || strings.Contains(help, "{username}") {
			t.Errorf("%s guide contains an unresolved placeholder", lang)
		}
	}
}

// aHelpSectionsText joins the help table of contents and every section message the way /help renders them.
func aHelpSectionsText(t *testing.T, app *app, lang string) string {
	t.Helper()
	text := app.guideText("help", lang)
	for _, section := range helpSectionIDs {
		sectionText, ok := app.helpSectionText(section, lang)
		if !ok {
			t.Fatalf("help section %q is not defined", section)
		}
		if strings.Contains(sectionText, "{username}") {
			t.Fatalf("%s help section %q contains an unresolved placeholder", lang, section)
		}
		if len([]rune(sectionText)) > 4096 {
			t.Errorf("%s help section %q is too long for a Telegram message: %d runes", lang, section, len([]rune(sectionText)))
		}
		text += "\n\n" + sectionText
	}
	return text
}

func TestBotCommandsAreLocalized(t *testing.T) {
	ru := botCommands("ru", false)
	en := botCommands("en", false)
	if len(ru) != 10 || len(en) != 10 || ru[1].Description == en[1].Description || ru[3].Command != "settings" || ru[4].Command != "history" || ru[5].Command != "export" || ru[6].Command != "cover" || ru[7].Command != "edit" || ru[8].Command != "notify" || ru[9].Command != "id" {
		t.Fatalf("unexpected localized commands: ru=%#v en=%#v", ru, en)
	}
	lastfm := botCommands("en", true)
	if len(lastfm) != 11 || lastfm[8].Command != "lastfm" || !reflect.DeepEqual(lastfm[:8], en[:8]) || !reflect.DeepEqual(lastfm[9:], en[8:]) {
		t.Fatalf("/lastfm must be listed before /notify only when configured: %#v", lastfm)
	}
	for _, commands := range [][]tgbotapi.BotCommand{ru, en, lastfm, botCommands("ru", true)} {
		for _, command := range commands {
			if command.Description == "" || len([]rune(command.Description)) > 256 {
				t.Errorf("invalid command description: %#v", command)
			}
		}
	}
}

func TestHelpCommandSendsLocalizedHTMLGuide(t *testing.T) {
	var sentText, parseMode, sentMarkup string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch filepath.Base(r.URL.Path) {
		case "getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot","username":"guide_bot"}}`)
		case "sendMessage":
			_ = r.ParseForm()
			sentText, parseMode, sentMarkup = r.FormValue("text"), r.FormValue("parse_mode"), r.FormValue("reply_markup")
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":10,"type":"private"}}}`)
		default:
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		}
	})
	bot, err := tgbotapi.NewBotAPIWithClient("token", "https://telegram.test/bot%s/%s", handlerClient{handler: handler})
	if err != nil {
		t.Fatal(err)
	}
	app := newApp(context.Background(), bot, nil)
	app.setLang(10, "ru")
	app.handleMessage(&tgbotapi.Message{
		Text:     "/help",
		Entities: []tgbotapi.MessageEntity{{Type: "bot_command", Offset: 0, Length: 5}},
		From:     &tgbotapi.User{ID: 10},
		Chat:     &tgbotapi.Chat{ID: 10, Type: "private"},
	})
	if parseMode != "HTML" || !strings.Contains(sentText, "справка e6akl4k") {
		t.Fatalf("unexpected help response: parse_mode=%q text=%q", parseMode, sentText)
	}
	if !strings.Contains(sentMarkup, `"help:search"`) || !strings.Contains(sentMarkup, `"help:formats"`) {
		t.Fatalf("help response must show section buttons: markup=%q", sentMarkup)
	}
	for _, section := range helpSectionIDs {
		if _, ok := app.helpSectionText(section, "ru"); !ok {
			t.Fatalf("help section %q must render in the guide", section)
		}
	}
}
