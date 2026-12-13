package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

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
	application := newAppWithServices(context.Background(), bot, nil, state, config{})
	message := &tgbotapi.Message{
		Text:     "/id @KNOWN_user",
		Entities: []tgbotapi.MessageEntity{{Type: "bot_command", Offset: 0, Length: 3}},
		From:     &tgbotapi.User{ID: 7, UserName: "Requester"},
		Chat:     &tgbotapi.Chat{ID: 7, Type: "private"},
	}
	if !application.handleAdminCommand(message) || !strings.Contains(reply, "4242") || !strings.Contains(reply, "@known_user") {
		t.Fatalf("unexpected /id reply: %q", reply)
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
