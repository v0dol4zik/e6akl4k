package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestSoundCloudShortPreviewFlight(t *testing.T) {
	const link = "https://on.soundcloud.com/abcd1234?utm_source=app"
	d, calls := searchFixture(t, `
while [ ! -e "$0.ready" ]; do sleep 0.01; done
printf '%s' '{"id":"321","title":"Track","artist":"Artist","extractor":"soundcloud","duration":180}'
exit 0`)
	a := newApp(t.Context(), nil, d)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	first, cancel := context.WithCancel(ctx)
	defer cancel()
	left := make(chan error, 1)
	go func() { _, err := a.inspectURL(first, link); left <- err }()
	type result struct {
		p   mediaPreview
		err error
	}
	out := make(chan result, 3)
	for _, raw := range []string{link, link, link + "2"} {
		go func() { p, err := a.inspectURL(ctx, raw); out <- result{p, err} }()
	}
	for {
		a.shortLinks.mu.Lock()
		call := a.shortLinks.m[link]
		ready := call != nil && call.refs == 3 && len(a.shortLinks.m) == 2
		a.shortLinks.mu.Unlock()
		if ready {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("wrong set of in-flight requests")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-left; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.bin+".ready", nil, 0600); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		r := <-out
		if r.err != nil || r.p.SourceID != "321" || r.p.probe == nil || r.p.probe.ID != "321" || !previewCanSkipProbe(r.p.URL, r.p) {
			t.Fatal(r)
		}
		r.p.probe.ID = "changed"
	}
	if calls() != 2 {
		t.Fatalf("want one probe per simultaneous URL, got %d", calls())
	}
	if _, err := a.inspectURL(ctx, link); err != nil || calls() != 3 {
		t.Fatal("later request did not recheck access", err)
	}
	for _, raw := range []string{"https://on.soundcloud.com.evil.test/id", "https://soundcloud.com/user/title", "https://on.soundcloud.com/id/other"} {
		if soundCloudShare.MatchString(raw) {
			t.Fatal(raw)
		}
	}
}
