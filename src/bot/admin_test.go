package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"musicbot/src/internal/locale"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestStorePersistsAdminsAndAudit(t *testing.T) {
	state, err := openStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	ctx := context.Background()
	if changed, err := state.addAdmin(ctx, 20, 10); err != nil || !changed {
		t.Fatalf("add admin changed=%v err=%v", changed, err)
	}
	if changed, err := state.addAdmin(ctx, 20, 10); err != nil || changed {
		t.Fatalf("duplicate admin changed=%v err=%v", changed, err)
	}
	if !state.isDynamicAdmin(ctx, 20) {
		t.Fatal("dynamic admin was not persisted")
	}
	state.audit(ctx, 20, "addadmin", 20, "")
	log, err := state.auditLog(ctx, 10)
	if err != nil || len(log) != 1 || log[0].Action != "addadmin" {
		t.Fatalf("audit=%#v err=%v", log, err)
	}
	if changed, err := state.deleteAdmin(ctx, 20); err != nil || !changed {
		t.Fatalf("delete admin changed=%v err=%v", changed, err)
	}
}

func TestOwnerAndDynamicAdminRoles(t *testing.T) {
	state, err := openStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if _, err := state.addAdmin(context.Background(), 20, 10); err != nil {
		t.Fatal(err)
	}
	application := newAppWithServices(context.Background(), nil, nil, state, config{AdminIDs: map[int64]bool{10: true}})
	if !application.isOwner(10) || !application.isAdmin(10) || !application.isAdmin(20) || application.isOwner(20) || application.isAdmin(30) {
		t.Fatalf("unexpected roles owner10=%v admin10=%v admin20=%v owner20=%v admin30=%v", application.isOwner(10), application.isAdmin(10), application.isAdmin(20), application.isOwner(20), application.isAdmin(30))
	}
}

func TestIDCommandResolvesObservedUsername(t *testing.T) {
	state, err := openStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if err := state.observeTelegramUser(context.Background(), &tgbotapi.User{ID: 4242, UserName: "Known_User"}); err != nil {
		t.Fatal(err)
	}
	var reply string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch filepath.Base(r.URL.Path) {
		case "getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot","username":"test_bot"}}`)
		case "sendMessage":
			_ = r.ParseForm()
			reply = r.FormValue("text")
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":7,"type":"private"}}}`)
		default:
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		}
	})
	bot, err := tgbotapi.NewBotAPIWithClient("token", "https://telegram.test/bot%s/%s", handlerClient{handler: handler})
	if err != nil {
		t.Fatal(err)
	}
	application := newAppWithServices(context.Background(), bot, nil, state, config{AdminIDs: map[int64]bool{7: true}, RateLimit: 2})
	message := &tgbotapi.Message{
		Text:     "/id @KNOWN_user",
		Entities: []tgbotapi.MessageEntity{{Type: "bot_command", Offset: 0, Length: 3}},
		From:     &tgbotapi.User{ID: 7, UserName: "Requester"},
		Chat:     &tgbotapi.Chat{ID: 7, Type: "private"},
	}
	if !application.handleAdminCommand(message) || !strings.Contains(reply, "4242") || !strings.Contains(reply, "@known_user") {
		t.Fatalf("unexpected /id reply: %q", reply)
	}
	application.handleAdminCommand(lastfmCommand(7, "/id @unknown_user"))
	if !strings.Contains(reply, "@unknown_user") {
		t.Fatal(reply)
	}
	application.handleAdminCommand(message)
	if strings.Contains(reply, "4242") || !strings.Contains(reply, "слишком много запросов") {
		t.Fatalf("lookup not limited: %q", reply)
	}
	application.handleAdminCommand(lastfmCommand(7, "/id"))
	if !strings.Contains(reply, "<code>7</code>") {
		t.Fatalf("self lookup limited: %q", reply)
	}
}

func TestLegacyModerationIsInert(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`CREATE TABLE bans(user_id INTEGER PRIMARY KEY);INSERT INTO bans VALUES(11)`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, _, tg := newNoticeTestApp(t)
	a.store = s
	for _, cmd := range []string{"/ban 11", "/unban 11", "/pardon 11", "/banlist"} {
		if a.handleAdminCommand(lastfmCommand(10, cmd)) {
			t.Fatalf("still handled: %s", cmd)
		}
	}
	if !a.handleUpdate(tgbotapi.Update{Message: lastfmCommand(11, "/id")}) {
		t.Fatal("ignored user")
	}
	if got := tg.snapshot(); len(got) != 1 || !strings.Contains(got[0].text, "<code>11</code>") {
		t.Fatalf("self lookup: %+v", got)
	}
	if err := s.setLanguage(a.ctx, 11, "en"); err != nil {
		t.Fatal(err)
	}
	if recipients, _, err := s.noticeRecipients(a.ctx, 10); err != nil || len(recipients) != 1 || recipients[0].UserID != 11 {
		t.Fatalf("recipients: %v %v", recipients, err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM bans`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("legacy table modified: %d %v", n, err)
	}
}

func TestUsernameDirectoryAccessAndExpiry(t *testing.T) {
	a, s, bot := newNoticeTestApp(t)
	if _, err := s.addAdmin(a.ctx, 15, 10); err != nil {
		t.Fatal(err)
	}
	u := &tgbotapi.User{ID: 4242, UserName: "Known_User"}
	if err := s.observeTelegramUser(a.ctx, u); err != nil {
		t.Fatal(err)
	}
	cmd := lastfmCommand(15, "/id @known_user")
	cmd.Chat.ID = 11
	a.handleAdminCommand(cmd)
	if got := bot.snapshot(); len(got) != 1 || got[0].text != locale.Text("personal_private_only", "ru") {
		t.Fatal(got)
	}
	cmd.Chat.ID = 15
	a.handleAdminCommand(cmd)
	if got := bot.snapshot(); len(got) != 1 || !strings.Contains(got[0].text, "4242") {
		t.Fatal(got)
	}
	if _, err := s.db.Exec(`UPDATE telegram_users SET updated_at=unixepoch()-30*86400 WHERE user_id=4242`); err != nil {
		t.Fatal(err)
	}
	a.handleAdminCommand(cmd)
	if got := bot.snapshot(); len(got) != 1 || got[0].text != locale.Text("id_lookup_unknown", "ru", "username", "@known_user") {
		t.Fatal(got)
	}
	if got := s.telegramUsername(a.ctx, u.ID); got != "" {
		t.Fatalf("stale name: %q", got)
	}
	if err := s.cleanup(a.ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM telegram_users WHERE user_id=4242`).Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if err := s.observeTelegramUser(a.ctx, u); err != nil {
		t.Fatal(err)
	}
	if id, ok, err := s.telegramUserIDByUsername(a.ctx, u.UserName); err != nil || !ok || id != u.ID {
		t.Fatal(id, ok, err)
	}
}
