package main

import (
	"path/filepath"
	"strings"
	"testing"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"musicbot/src/internal/locale"
)

func TestAdminPrivacyCommands(t *testing.T) {
	a, s, bot := newNoticeTestApp(t)
	if _, err := s.addAdmin(a.ctx, 15, 10); err != nil {
		t.Fatal(err)
	}
	s.audit(a.ctx, 10, "audit-marker", 987654, "")
	a.cfg.ErrorChatID = -20
	for _, cmd := range []string{"/id @known_user", "/admins", "/userinfo 987654", "/adminlog", "/stats", "/status", "/jobs", "/perf", "/perf last", "/msgall preview-marker"} {
		for _, tc := range []struct {
			id              int64
			kind, lang, key string
		}{
			{10, "group", "en", "personal_private_only"},
			{15, "supergroup", "ru", "personal_private_only"},
			{11, "group", "en", "admin_forbidden"},
			{11, "private", "en", "admin_forbidden"},
		} {
			m := lastfmCommand(tc.id, cmd)
			dest := "11"
			if tc.kind != "private" {
				m.Chat = &tg.Chat{ID: -20, Type: tc.kind}
				dest = "-20"
			}
			a.handleMessage(m)
			if got := bot.snapshot(); len(got) != 1 || got[0].method != "sendMessage" || got[0].chatID != dest || got[0].text != locale.Text(tc.key, tc.lang) || got[0].markup != "" {
				t.Errorf("%s %s %d: %+v", cmd, tc.kind, tc.id, got)
			}
		}
	}
	if len(a.notices) != 0 {
		t.Error("group preview queued a notice")
	}
	for cmd, marker := range map[string]string{
		"/userinfo 987654": "987654", "/adminlog": "audit-marker",
		"/admins": "15", "/stats": "statistics", "/perf": "performance",
		"/status": "bot is running", "/jobs": "bot is running",
	} {
		a.handleMessage(lastfmCommand(10, cmd))
		if got := bot.snapshot(); len(got) != 1 || got[0].chatID != "10" || !strings.Contains(got[0].text, marker) {
			t.Errorf("private %s: %+v", cmd, got)
		}
	}
	m := lastfmCommand(11, "/id")
	m.Chat = &tg.Chat{ID: -20, Type: "group"}
	a.handleMessage(m)
	if got := bot.snapshot(); len(got) != 1 || got[0].chatID != "-20" || !strings.Contains(got[0].text, "11") {
		t.Fatal(got)
	}
}

func TestAdminPrivacyTrace(t *testing.T) {
	a, s, bot := newNoticeTestApp(t)
	// Missing binary and output directory exercise the offline text fallback.
	a.downloader.downloadDir = filepath.Join(t.TempDir(), "missing")
	m := lastfmCommand(10, "/log fresh https://youtu.be/TraceMarker")
	m.Chat = &tg.Chat{ID: -20, Type: "supergroup"}
	a.handleMessage(m)
	if got := bot.snapshot(); len(got) != 1 || got[0].chatID != "-20" || got[0].text != locale.Text("personal_private_only", "en") {
		t.Errorf("group trace: %+v", got)
	}
	if rows, err := s.auditLog(a.ctx, 5); err != nil || len(rows) != 0 {
		t.Errorf("trace started: %v %v", rows, err)
	}
	a.handleMessage(lastfmCommand(10, m.Text))
	got := bot.snapshot()
	if len(got) == 0 || !strings.Contains(got[len(got)-1].text, "mode=fresh url=[redacted]") {
		t.Fatalf("private trace: %+v", got)
	}
	for _, call := range got {
		if call.chatID != "10" {
			t.Fatal(call)
		}
	}
}

func TestAdminPrivacyCallbacks(t *testing.T) {
	a, s, bot := newNoticeTestApp(t)
	a.cfg.ErrorChatID = -30
	a.cfg.CacheChatID = -20
	key, err := a.storeNotice(pendingNotice{AdminID: 10, ChatID: 10, notice: notice{Text: "preview-marker"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{noticeConfirmCallback + key + ":no", cookieCheckCallback, "erp:copy:marker"} {
		for _, chat := range []*tg.Chat{{ID: -20, Type: "group"}, {ID: 11, Type: "private"}, nil} {
			cb := lastfmCallback(10, data)
			cb.Message.Chat = chat
			a.handleCallback(cb)
			if got := bot.snapshot(); len(got) != 0 {
				t.Errorf("%s: %+v", data, got)
			}
		}
	}
	// A disabled operator destination must not disable private report actions.
	a.cfg.ErrorChatID, a.cfg.CacheChatID = 0, 0
	private := lastfmCallback(10, "erp:copy:marker")
	a.handleCallback(private)
	if got := bot.snapshot(); len(got) != 1 || got[0].chatID != "10" || !strings.Contains(got[0].text, "marker") {
		t.Fatalf("private callback: %+v", got)
	}
	// The cache channel only hosts reports when no error chat is set.
	a.cfg.CacheChatID = -20
	report := lastfmCallback(10, "erp:copy:marker")
	report.Message.Chat = &tg.Chat{ID: -20, Type: "channel"}
	a.handleCallback(report)
	if got := bot.snapshot(); len(got) != 1 || got[0].chatID != "10" || !strings.Contains(got[0].text, "marker") {
		t.Fatalf("operator callback: %+v", got)
	}
	if _, ok := a.notices[key]; !ok {
		t.Error("foreign callback consumed notice")
	}
	legacy, err := a.storeNotice(pendingNotice{AdminID: 10, ChatID: -20})
	if err != nil {
		t.Fatal(err)
	}
	cb := lastfmCallback(10, noticeConfirmCallback+legacy+":go")
	cb.Message.Chat = &tg.Chat{ID: -20, Type: "supergroup"}
	// Keep the worker busy so even an unguarded send never spawns a broadcaster.
	a.beginBroadcast()
	defer a.endBroadcast()
	a.handleCallback(cb)
	if got := bot.snapshot(); len(got) != 0 {
		t.Errorf("legacy send reached broadcast: %+v", got)
	}
	a.handleCallback(lastfmCallback(10, noticeConfirmCallback+legacy+":no"))
	if _, ok := a.notices[legacy]; !ok {
		t.Error("private callback consumed group notice")
	}
	if rows, err := s.auditLog(a.ctx, 5); err != nil || len(rows) != 0 {
		t.Fatalf("unexpected admin work: %v %v", rows, err)
	}
}

func TestAdminPrivacyActionResults(t *testing.T) {
	a, s, bot := newNoticeTestApp(t)
	for _, cmd := range []string{
		"/addadmin 987654", "/addadmin 987654", "/deladmin 987654", "/deladmin 987654",
		"/addadmin 10", "/deladmin 10", "/msg 12 muted-marker", "/msg 15 delivered-marker",
	} {
		m := lastfmCommand(10, cmd)
		m.Chat = &tg.Chat{ID: -20, Type: "group"}
		a.handleMessage(m)
		got := bot.snapshot()
		if cmd == "/msg 15 delivered-marker" {
			if len(got) != 2 || got[0].chatID != "15" || got[0].text != "delivered-marker" {
				t.Fatal(got)
			}
			got = got[1:]
		}
		if len(got) != 1 || got[0].chatID != "-20" || got[0].text != locale.Text("admin_processed", "en") {
			t.Errorf("%s: %+v", cmd, got)
		}
	}
	if rows, err := s.auditLog(a.ctx, 5); err != nil || len(rows) != 3 || a.isAdmin(987654) {
		t.Fatalf("actions changed: %v %v", rows, err)
	}
}

func TestAdminPrivacyRejectsBeforeLookup(t *testing.T) {
	a, s, bot := newNoticeTestApp(t)
	// The owner's identity and language are cached. With idle pooling disabled,
	// any database lookup would return a connection and increment MaxIdleClosed.
	s.db.SetMaxIdleConns(0)
	before := s.db.Stats().MaxIdleClosed
	group := &tg.Chat{ID: -20, Type: "group"}
	for _, cmd := range []string{"/userinfo 987654", "/adminlog", "/msgall preview-marker"} {
		m := lastfmCommand(10, cmd)
		m.Chat = group
		a.handleMessage(m)
		if got := bot.snapshot(); len(got) != 1 || got[0].text != locale.Text("personal_private_only", "en") {
			t.Fatal(got)
		}
	}
	cb := lastfmCallback(10, "erp:copy:marker")
	cb.Message.Chat = group
	a.handleCallback(cb)
	if got := bot.snapshot(); len(got) != 0 {
		t.Fatal(got)
	}
	if s.db.Stats().MaxIdleClosed != before {
		t.Fatal("rejected request accessed the store")
	}
}

func TestAdminPrivacyActionBoundaries(t *testing.T) {
	a, s, bot := newNoticeTestApp(t)
	if _, err := s.addAdmin(a.ctx, 15, 10); err != nil {
		t.Fatal(err)
	}
	group := &tg.Chat{ID: -20, Type: "supergroup"}
	send := func(id int64, cmd string) []noticeCall {
		m := lastfmCommand(id, cmd)
		m.Chat = group
		a.handleMessage(m)
		return bot.snapshot()
	}
	for usage, commands := range map[string][]string{
		"/msg <tg_id> <текст> — или ответом на сообщение": {
			"/msg -20 private-marker", "/msg -100123 private-marker", "/msg 0 private-marker",
			"/msg @unknown private-marker", "/msg 987654",
		},
		"/addadmin <tg_id>": {"/addadmin @unknown"},
		"/deladmin <tg_id>": {"/deladmin"},
	} {
		for _, cmd := range commands {
			got := send(10, cmd)
			if len(got) != 1 || got[0].chatID != "-20" || got[0].text != adminUsage("en", usage) {
				t.Errorf("%s: %+v", cmd, got)
			}
		}
	}
	for _, cmd := range []string{"/addadmin 11", "/deladmin 15"} {
		if got := send(15, cmd); len(got) != 1 || got[0].chatID != "-20" || got[0].text != locale.Text("admin_forbidden", "ru") {
			t.Fatal(got)
		}
	}
	if got := send(11, "/msg 15 private-marker"); len(got) != 1 || got[0].text != locale.Text("admin_forbidden", "en") {
		t.Fatal(got)
	}
	// The fixture returns Telegram 403 for user 14. Only that user is targeted.
	got := send(15, "/msg 14 private-marker")
	if len(got) != 2 || got[0].chatID != "14" || got[0].text != "private-marker" || got[1].chatID != "-20" || got[1].text != locale.Text("admin_processed", "ru") {
		t.Fatal(got)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"/addadmin 987654", "/deladmin 987654"} {
		if got := send(10, cmd); len(got) != 1 || got[0].chatID != "-20" || got[0].text != locale.Text("admin_processed", "en") {
			t.Fatal(got)
		}
	}
}
