package main

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"musicbot/src/internal/locale"
)

// A cold text lookup should be able to finish even while Telegram is still
// acknowledging the status. The result must edit that message, never race it.
func TestTextLookupOverlapsStatusAndSkipsWarmStatus(t *testing.T) {
	h := newBatchHarness(t)
	a := h.app
	d, calls := searchFixture(t, "")
	a.downloader = d
	const query = "Fixture query"
	base := a.bot.Client
	a.bot.Client = telegramClientFunc(func(req *http.Request) (*http.Response, error) {
		if filepath.Base(req.URL.Path) == "sendMessage" && req.FormValue("text") == locale.Text("searching", "en") {
			deadline := time.Now().Add(2 * time.Second)
			for {
				if _, ok := a.searches.get(searchKey(query)); ok {
					break
				}
				if time.Now().After(deadline) {
					t.Error("lookup blocked behind sendMessage")
					break
				}
				time.Sleep(time.Millisecond)
			}
		}
		return base.Do(req)
	})
	a.handlePrivateSearch(batchMessage(query), query, "en")
	a.handlePrivateSearch(batchMessage(query), query, "en")
	got := h.snapshot()
	if len(got) != 3 || got[0].method != "sendMessage" || got[0].text != locale.Text("searching", "en") || got[1].method != "editMessageText" || got[1].form.Get("message_id") != "1" || got[2].method != "sendMessage" || got[1].text != got[2].text || got[1].markup == "" || got[2].markup == "" || got[1].markup == got[2].markup || calls() != 1 {
		t.Fatalf("wrong status or choices: calls=%d, messages=%+v", calls(), got)
	}
}
