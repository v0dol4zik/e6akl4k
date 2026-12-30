package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPrivateHistorySearch(t *testing.T) {
	const query = "artist — Demo (Live)"
	const id = "abcdefghijk"
	for _, scenario := range []string{"full", "pick", "disabled", "warm", "other", "group", "wrong chat", "version", "changed", "expired", "cleared", "preference", "bounded", "not delivered", "other provider"} {
		t.Run(scenario, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			ctx := t.Context()
			msg := batchMessage(query)
			a.cfg.HistorySearch = scenario != "disabled"
			entry := cachedAudio{Key: sourceCacheKey("youtube", id, "mp3", "320"), Artist: "Artist", Title: "Artist - Demo (Live)", Duration: "3:12", FileID: "mine", Format: "mp3", Quality: "320", Size: 123}
			status := "delivered"
			user := int64(10)
			switch scenario {
			case "group":
				msg.Chat.Type = "group"
				msg.Chat.ID = -100
			case "wrong chat":
				msg.Chat.ID = 11
			case "other":
				user = 11
			case "not delivered":
				status = "failed"
			case "version":
				msg.Text = "Demo"
			case "other provider":
				entry.Key = sourceCacheKey("vk_video", id, "mp3", "320")
			case "warm":
				a.searches.put(searchKey(query), searchPage{videos: []searchVideo{{id: "00000000000", title: "Fresh"}}})
			case "preference":
				if err := a.setPreference(10, "mp3", "best"); err != nil {
					t.Fatal(err)
				}
			case "pick":
				if err := a.setPreference(10, "mp3", "320"); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				h.state.recordDownload(ctx, user, "youtube", "mp3:320", status, time.Second, "", entry.Key, entry.Title, entry.Artist)
			}
			if scenario == "changed" {
				entry.Title = "Other"
			}
			if err := h.state.putCachedAudio(ctx, entry); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "expired":
				if _, err := h.state.db.Exec(`UPDATE audio_cache SET updated_at=1`); err != nil {
					t.Fatal(err)
				}
			case "cleared":
				if err := h.state.clearHistory(ctx, 10); err != nil {
					t.Fatal(err)
				}
			case "bounded":
				for range 50 {
					h.state.recordDownload(ctx, 10, "youtube", "mp3:320", "failed", 0, "", "", "", "")
				}
			}
			a.handlePrivateSearch(msg, msg.Text, "en")
			calls := h.snapshot()
			last := calls[len(calls)-1]
			if scenario != "full" && scenario != "pick" {
				if strings.Contains(last.markup, "ytmore:") || !strings.Contains(last.markup, "pick:") {
					t.Fatalf("unexpected result: %#v", last)
				}
				return
			}
			if len(calls) != 1 || strings.Count(last.markup, "pick:") != 1 || !strings.Contains(last.markup, "ytmore:") || !strings.Contains(last.text, "history") {
				t.Fatal(calls)
			}
			if _, ok := a.searches.get(searchKey(query)); ok {
				t.Fatal("history leaked into shared search")
			}
			key := h.pendingKey(t)
			pending, _ := a.getURL(key, 10, 10)
			if data, err := json.Marshal(pending); err != nil || strings.Contains(string(data), query) {
				t.Fatal("query in receipt")
			}
			if scenario == "pick" {
				a.handleCallback(batchCallback("pick:" + key))
				for _, c := range h.snapshot() {
					if c.method == "sendAudio" && c.audio == "mine" {
						return
					}
				}
				t.Fatal("missed file_id")
			}
			bad := batchCallback("ytmore:" + key)
			bad.From.ID = 11
			bad.Message.Chat.ID = 11
			a.handleCallback(bad)
			if _, ok := a.searches.get(searchKey(query)); ok {
				t.Fatal("unscoped lookup")
			}
			a.handleCallback(batchCallback("ytmore:" + key))
			calls = h.snapshot()
			last = calls[len(calls)-1]
			if _, ok := a.searches.get(searchKey(query)); !ok || !strings.Contains(last.markup, "First") || strings.Contains(last.markup, "ytmore:") {
				t.Fatalf("full search: %#v", last)
			}
		})
	}
}

func TestPrivateHistorySearchBusyDatabase(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	const user = 103
	if err := a.store.setUserPreference(t.Context(), user, "mp3", "320"); err != nil {
		t.Fatal(err)
	}
	// The only connection stays occupied until the optional lookup returns.
	// Do not turn a timed-out preference read into a cached 'ask every time'.
	conn, err := a.store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	done := make(chan []inlineCandidate, 1)
	go func() { done <- a.historyCandidates(ctx, user, "Song") }()
	select {
	case got := <-done:
		if len(got) != 0 {
			t.Fatal("unexpected history hit")
		}
	case <-time.After(time.Second):
		conn.Close()
		<-done
		t.Fatal("history lookup blocked on preference read past its deadline")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if format, quality, ok := a.getPreference(user); !ok || format != "mp3" || quality != "320" {
		t.Fatal("lost saved preference after lookup timeout")
	}
}
