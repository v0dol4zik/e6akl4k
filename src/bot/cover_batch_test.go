package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
)

func TestCoverBatchOrdering(t *testing.T) {
	for _, workers := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d slots", workers), func(t *testing.T) {
			telegram := &exportTelegram{}
			a := newExportTestApp(t, telegram)
			a.lookups = queue.NewGate(workers, 0)
			png := testPNG(t, 8, 8)
			finishedSecond := make(chan struct{})
			orig := makeResolverClient
			t.Cleanup(func() { makeResolverClient = orig })
			makeResolverClient = func() httpDoer {
				return handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/album/1", "/album/2", "/album/3":
						id := strings.TrimPrefix(r.URL.Path, "/album/")
						fmt.Fprintf(w, `{"title":"Record %s","artist":{"name":"Artist"},"cover_xl":"https://e-cdns-images.dzcdn.net/%s.png"}`, id, id)
					case "/1.png":
						if workers == 2 {
							select {
							case <-finishedSecond:
							case <-time.After(3 * time.Second):
								t.Error("no speculative fetch")
							}
						}
						w.Write(png)
					case "/2.png":
						if workers == 1 {
							if n, _, _ := a.lookups.Snapshot(); n != 1 {
								t.Errorf("active=%d", n)
							}
						}
						w.Write(png)
						close(finishedSecond)
					case "/3.png":
						w.Write(png)
					default:
						t.Errorf("unexpected path %s", r.URL.Path)
						http.NotFound(w, r)
					}
				})}
			}
			a.runExportJobs(10, 10, []string{"https://www.deezer.com/album/1", "https://www.deezer.com/album/2", "https://open.spotify.com/track/abc", "https://www.deezer.com/album/3"}, "en", true)
			var got []string
			for _, call := range telegram.snapshot() {
				if call.method == "sendDocument" {
					got = append(got, call.fileName)
				} else if call.text == locale.Text("cover_unsupported", "en") {
					got = append(got, "unsupported")
				}
			}
			if strings.Join(got, ",") != "Artist - Record 1.png,Artist - Record 2.png,unsupported,Artist - Record 3.png" {
				t.Fatalf("received %q", got)
			}
			if n, w, _ := a.lookups.Snapshot(); n+w != 0 {
				t.Fatalf("slots in use: %d+%d", n, w)
			}
		})
	}
}
