package main

import (
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"musicbot/src/internal/locale"
	"testing"
)

func TestPersonalCommandsRejectGroupAndStaleButtons(t *testing.T) {
	a, s, bot := newNoticeTestApp(t)
	group := &tg.Chat{ID: -2, Type: "supergroup"}
	if err := s.setLastfmUser(a.ctx, 10, "personal"); err != nil {
		t.Fatal(err)
	}
	s.recordDownload(a.ctx, 10, "youtube", "mp3:320", "delivered", 0, "", "key", "PrivateTrack", "name")
	for _, cmd := range []string{"/history", "/lastfm", "/lastfm off"} {
		m := lastfmCommand(10, cmd)
		m.Chat = group
		a.handleMessage(m)
		if got := bot.snapshot(); len(got) != 1 || got[0].text != locale.Text("personal_private_only", a.langOrDefault(10)) {
			t.Fatalf("%s: %+v", cmd, got)
		}
	}
	for _, data := range []string{"hist:clear", "lfm:10:off", "lfs:old:1"} {
		cb := lastfmCallback(10, data)
		cb.Message.Chat = group
		a.handleCallback(cb)
		if got := bot.snapshot(); len(got) > 0 {
			t.Fatal(got)
		}
	}
	items, err := s.recentDownloads(a.ctx, 10, 5)
	if err != nil || len(items) != 1 || s.lastfmUser(a.ctx, 10) != "personal" {
		t.Fatal("personal data changed through a group")
	}
}
