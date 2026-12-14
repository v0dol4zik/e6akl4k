package main

import (
	"strings"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"musicbot/src/internal/locale"
)

func checkLastfmAudience(t *testing.T, s *store, id int64, exists, subscribed bool) {
	t.Helper()
	ctx := t.Context()
	var found bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE user_id=?)`, id).Scan(&found); err != nil || found != exists {
		t.Errorf("user %d exists=%v, want %v: %v", id, found, exists, err)
	}
	recipients, _, err := s.noticeRecipients(ctx, 99)
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, r := range recipients {
		if r.UserID == id {
			listed = true
		}
	}
	if allowed, err := s.broadcastAllowed(ctx, id); err != nil || allowed != subscribed || listed != subscribed {
		t.Errorf("user %d: listed=%v allowed=%v want %v: %v", id, listed, allowed, subscribed, err)
	}
}

func TestLastfmUnlinkMissing(t *testing.T) {
	for _, path := range []string{"store", "command", "owner", "foreign", "malformed"} {
		t.Run(path, func(t *testing.T) {
			a, s := newLastfmTestApp(t, &exportTelegram{})
			checkLastfmAudience(t, s, 42, false, false)
			switch path {
			case "store":
				if err := s.setLastfmUser(a.ctx, 42, ""); err != nil {
					t.Fatal(err)
				}
			case "command":
				msg := lastfmCommand(42, "/lastfm off")
				msg.From.UserName = "Test_User"
				if !a.handleUpdate(tgbotapi.Update{UpdateID: 1, Message: msg}) {
					t.Fatal("command failed")
				}
				var username string
				if err := s.db.QueryRow(`SELECT username FROM telegram_users WHERE user_id=42`).Scan(&username); err != nil || username != "test_user" {
					t.Fatalf("directory=%q: %v", username, err)
				}
			default:
				data := map[string]string{"owner": "lfm:42:unlink", "foreign": "lfm:43:unlink", "malformed": "lfm:42:unlink:extra"}[path]
				if !a.handleUpdate(tgbotapi.Update{UpdateID: 1, CallbackQuery: lastfmCallback(42, data)}) {
					t.Fatal("callback failed")
				}
			}
			checkLastfmAudience(t, s, 42, false, false)
		})
	}
}

func TestLastfmUnlinkAliases(t *testing.T) {
	for _, tc := range []struct{ arg, tag, lang, key string }{
		{"off", "", "en", testLastfmKey}, {"  UnLiNk  ", "xx", "en", ""}, {"ВЫКЛ", "ru-RU", "ru", testLastfmKey}, {"отвязать", "ru", "ru", ""},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			tg := &exportTelegram{}
			a, s := newLastfmTestApp(t, tg)
			a.cfg.LastfmAPIKey = tc.key
			fake := &lastfmFake{}
			fake.install(t)
			msg := lastfmCommand(42, "/lastfm "+tc.arg)
			msg.From.LanguageCode = tc.tag
			if !a.handleUpdate(tgbotapi.Update{Message: msg}) {
				t.Fatal("command failed")
			}
			key := "lastfm_unlinked"
			if tc.key == "" {
				key = "lastfm_unlinked_off"
			}
			if calls := tg.snapshot(); len(calls) != 1 || calls[0].text != locale.Text(key, tc.lang) || fake.lastQuery() != nil {
				t.Fatalf("unexpected unlink: %+v", calls)
			}
			checkLastfmAudience(t, s, 42, false, false)
			if _, ok := a.getLang(42); ok {
				t.Fatal("unlink cached a language")
			}
			msg = lastfmCommand(42, "/help")
			msg.From.LanguageCode = tc.tag
			if !a.handleUpdate(tgbotapi.Update{Message: msg}) {
				t.Fatal("help failed")
			}
			if p, ok := s.languagePreference(a.ctx, 42); !ok || !p.automatic || p.lang != tc.lang {
				t.Fatalf("normal registration: %+v", p)
			}
		})
	}
}

func TestLastfmUnlinkPreferences(t *testing.T) {
	for _, tc := range []struct {
		name, key           string
		auto, muted, button bool
	}{
		{"command", testLastfmKey, true, true, false}, {"disabled command", "", false, false, false},
		{"button", testLastfmKey, false, true, true}, {"disabled button", "", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := &exportTelegram{}
			a, s := newLastfmTestApp(t, tg)
			a.cfg.LastfmAPIKey = tc.key
			fake := &lastfmFake{}
			fake.install(t)
			if _, err := s.db.Exec(`INSERT INTO users(user_id,language,language_auto,default_format,default_quality,notifications_off,lastfm_user,updated_at) VALUES(42,'ru',?,'mp3','320',?,'RJ',1)`, tc.auto, tc.muted); err != nil {
				t.Fatal(err)
			}
			checkLastfmAudience(t, s, 42, true, !tc.muted)
			for i := 1; i <= 2; i++ {
				u := tgbotapi.Update{UpdateID: i}
				if tc.button {
					u.CallbackQuery = lastfmCallback(42, "lfm:42:unlink")
					u.CallbackQuery.From.LanguageCode = "en"
				} else {
					u.Message = lastfmCommand(42, "/lastfm off")
					u.Message.From.LanguageCode = "en"
				}
				if !a.handleUpdate(u) {
					t.Fatal("unlink failed")
				}
				want := "профиль last.fm отвязан."
				if tc.key != "" {
					want += " привязать снова: <code>/lastfm ник</code>"
				}
				if calls := tg.snapshot(); len(calls) != 1 || calls[0].text != want || fake.lastQuery() != nil {
					t.Fatalf("unexpected response: %+v", calls)
				}
				var unchanged bool
				if err := s.db.QueryRow(`SELECT lastfm_user='' AND language='ru' AND language_auto=? AND default_format='mp3' AND default_quality='320' AND notifications_off=? AND updated_at>1 FROM users WHERE user_id=42`, tc.auto, tc.muted).Scan(&unchanged); err != nil || !unchanged {
					t.Fatalf("unexpected profile: %v", err)
				}
				checkLastfmAudience(t, s, 42, true, !tc.muted)
				if i == 1 {
					if _, err := s.db.Exec(`CREATE TRIGGER no_rewrite BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT,'unexpected rewrite'); END`); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestLastfmUnlinkRejected(t *testing.T) {
	tg := &exportTelegram{}
	a, s := newLastfmTestApp(t, tg)
	if err := s.setLastfmUser(a.ctx, 42, "private"); err != nil {
		t.Fatal(err)
	}
	group := &tgbotapi.Chat{ID: -2, Type: "group"}
	msg := lastfmCommand(42, "/lastfm off")
	msg.Chat = group
	cb := lastfmCallback(42, "lfm:42:unlink")
	cb.Message.Chat = group
	for _, u := range []tgbotapi.Update{
		{Message: lastfmCommand(42, "/lastfm@other_bot off")}, {Message: lastfmCommand(43, "/lastfm@other_bot off")},
		{CallbackQuery: lastfmCallback(43, "lfm:42:unlink")}, {CallbackQuery: lastfmCallback(42, "lfm:042:unlink")},
		{CallbackQuery: lastfmCallback(42, "lfm:42:unlink:extra")}, {CallbackQuery: cb}, {Message: msg},
	} {
		if !a.handleUpdate(u) {
			t.Fatal("dispatch failed")
		}
	}
	if calls := tg.snapshot(); len(calls) != 1 || calls[0].text != locale.Text("personal_private_only", a.langOrDefault(42)) || s.lastfmUser(a.ctx, 42) != "private" {
		t.Fatalf("privacy: %+v", calls)
	}
	checkLastfmAudience(t, s, 43, false, false)
}

func TestLastfmUnlinkFailure(t *testing.T) {
	tg := &exportTelegram{}
	a, s := newLastfmTestApp(t, tg)
	if err := s.setLastfmUser(a.ctx, 42, "RJ"); err != nil {
		t.Fatal(err)
	}
	if err := s.setLanguage(a.ctx, 42, "en"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER deny BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT,'sensitive'); END`); err != nil {
		t.Fatal(err)
	}
	for _, db := range []*store{s, nil} {
		a.store = db
		for _, u := range []tgbotapi.Update{{Message: lastfmCommand(42, "/lastfm off")}, {CallbackQuery: lastfmCallback(42, "lfm:42:unlink")}} {
			if !a.handleUpdate(u) {
				t.Fatal("dispatch failed")
			}
			want := "couldn't unlink the last.fm profile. try again later."
			if db == nil {
				want = locale.Text("lastfm_disabled", "en")
			}
			if calls := tg.snapshot(); len(calls) != 1 || calls[0].text != want || strings.Contains(calls[0].text, "sensitive") || s.lastfmUser(a.ctx, 42) != "RJ" {
				t.Fatalf("failure: %+v", calls)
			}
		}
	}
}
