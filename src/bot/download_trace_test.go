package main

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestDownloadTraceIncludesRedactedCacheError(t *testing.T) {
	h := newBatchHarness(t)
	cacheTrack(t, h.state, "12", "Second")
	base := h.app.bot.Client.(handlerClient)
	var trace string
	h.app.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "sendAudio":
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"delivery rejected: https://example.test/track?k=private-key"}`)
			return
		case "sendDocument":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			trace = string(body)
		}
		base.handler.ServeHTTP(w, r)
	})}

	h.app.runDownloadTrace(10, 10, "https://youtu.be/12", false)
	if !strings.Contains(trace, "handled=true succeeded=false") ||
		!strings.Contains(trace, "delivery rejected: https://example.test/track[redacted]") ||
		strings.Contains(trace, "private-key") {
		t.Errorf("expected a handled cache failure with redacted details in trace, got %q", trace)
	}
}
