package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestYandexPreviewReuse(t *testing.T) {
	const track = "https://music.yandex.ru/album/23713700/track/107857822"
	p := mediaPreview{URL: track, SourceID: "107857822", TrackCount: 1, Extractor: "yandexmusic:track",
		probedAt: time.Now(), probe: &mediaInfo{ID: "107857822", Duration: 193, Extractor: "yandexmusic:track"}}
	if !previewCanSkipProbe(track+"?utm_source=web", p) {
		t.Fatal("matching track should reuse preview")
	}
	for _, raw := range []string{
		"https://music.yandex.ru/album/23713700", "https://music.yandex.ru/track/1",
		"https://api.music.yandex.ru/track/107857822", "https://music.yandex.ru.evil.example/track/107857822",
	} {
		if previewCanSkipProbe(raw, p) {
			t.Fatalf("reused preview for %s", raw)
		}
	}
	p.probedAt = time.Now().Add(-singleTrackPreviewTTL - time.Second)
	if previewCanSkipProbe(track, p) {
		t.Fatal("reused expired preview")
	}
}

func TestYandexSwitchConditions(t *testing.T) {
	for _, c := range []struct {
		stderr string
		err    error
		want   bool
	}{
		{"", errYandexSlowTransfer, true},
		{"HTTP Error 451", errors.New("failed"), true},
		{"connection refused", errors.New("failed"), true},
		{"HTTP Error 403", errors.New("stale signed URL"), false},
		{"track not available", errors.New("failed"), false},
		{"connection reset", nil, false},
	} {
		if got := yandexShouldSwitch(context.Background(), c.stderr, c.err); got != c.want {
			t.Errorf("%q %v got %v", c.stderr, c.err, got)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if yandexShouldSwitch(ctx, "", errYandexSlowTransfer) {
		t.Fatal("switched after cancellation")
	}
}

func TestYandexRouteFallbackReextracts(t *testing.T) {
	dir := t.TempDir()
	session := filepath.Join(dir, "session")
	if err := os.Mkdir(session, 0700); err != nil {
		t.Fatal(err)
	}
	bin, cookies, manifest, attempts := filepath.Join(dir, "yt-dlp"), filepath.Join(dir, "cookies"), filepath.Join(session, "manifest"), filepath.Join(dir, "attempts")
	t.Setenv("Y_TEST_ATTEMPTS", attempts)
	source := `#!/bin/sh
mode=extract
while [ "$#" -gt 0 ]; do
 case "$1" in
  --proxy) proxy="$2"; shift ;;
  --load-info) mode=cache; shift ;;
  --fake-manifest) manifest="$2"; shift ;;
 esac
 shift
done
printf '%s %s\n' "$proxy" "$mode" >> "$Y_TEST_ATTEMPTS"
if [ "$proxy" = "socks5h://primary.invalid:1080" ]; then
 echo connection refused >&2
 exit 1
fi
printf '%s\n' '{"id":"107857822","filepath":"track.mp3"}' > "$manifest"
`
	if err := os.WriteFile(bin, []byte(source), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cookies, []byte("# Netscape HTTP Cookie File\n.yandex.ru\tTRUE\t/\tTRUE\t2147483647\tSession_id\tvalue\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const track = "https://music.yandex.ru/track/107857822"
	d := &downloader{bin: bin, downloadDir: dir, yandexCookiesFile: cookies, probeCache: newProbeJSONCache(),
		yandexSingleProxy:   &url.URL{Scheme: "socks5h", Host: "primary.invalid:1080"},
		yandexFallbackProxy: &url.URL{Scheme: "socks5h", Host: "fallback.invalid:1080"}}
	d.probeCache.store(track, []byte(`{"id":"107857822"}`), false)
	argsFor := func(_ []int, _ string) []string { return []string{"--fake-manifest", manifest, "--", track} }
	_, err := d.runYandexSingleDownload(context.Background(), time.Now(), track, "mp3", "best", session, manifest, []int{1}, nil, 1, argsFor)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(attempts)
	if err != nil {
		t.Fatal(err)
	}
	want := "socks5h://primary.invalid:1080 cache\nsocks5h://fallback.invalid:1080 extract"
	if strings.TrimSpace(string(got)) != want {
		t.Fatalf("unexpected route sequence: %s", got)
	}
}

func TestYandexFallbackPreviewKeepsSignedURLOnItsRoute(t *testing.T) {
	dir := t.TempDir()
	bin, cookies, attempts := filepath.Join(dir, "yt-dlp"), filepath.Join(dir, "cookies"), filepath.Join(dir, "attempts")
	session := filepath.Join(dir, "session")
	if err := os.Mkdir(session, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("Y_TEST_ATTEMPTS", attempts)
	script := `#!/bin/sh
mode=probe
while [ "$#" -gt 0 ]; do
 case "$1" in
  --proxy) proxy="$2"; shift ;;
  --load-info) mode=cache; shift ;;
  --fake-manifest) manifest="$2"; shift ;;
 esac
 shift
done
printf '%s %s\n' "$proxy" "$mode" >> "$Y_TEST_ATTEMPTS"
if [ "$proxy" != "socks5h://fallback.invalid:1080" ]; then
 echo 'ERROR: HTTP Error 451' >&2
 printf 'null\n'
 exit 0
fi
if [ "$mode" = cache ]; then
 printf '%s\n' '{"id":"107857822","filepath":"track.mp3"}' > "$manifest"
else
 printf '%s\n' '{"id":"107857822","title":"Track","duration":193,"extractor":"yandexmusic:track"}'
fi
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cookies, []byte("# Netscape HTTP Cookie File\n.yandex.ru\tTRUE\t/\tTRUE\t2147483647\tSession_id\tvalue\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d := &downloader{bin: bin, downloadDir: dir, yandexCookiesFile: cookies, probeCache: newProbeJSONCache(), yandexSingleProxy: &url.URL{Scheme: "socks5h", Host: "primary.invalid:1080"}, yandexFallbackProxy: &url.URL{Scheme: "socks5h", Host: "fallback.invalid:1080"}}
	ctx := context.Background()
	const track = "https://music.yandex.ru/track/107857822"
	preview, err := d.preview(ctx, track)
	if err != nil || preview.Title != "Track" {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	manifest := filepath.Join(session, "manifest")
	argsFor := func(_ []int, _ string) []string { return []string{"--fake-manifest", manifest, "--", track} }
	if _, err := d.runYandexSingleDownload(ctx, time.Now(), track, "mp3", "best", session, manifest, []int{1}, nil, 1, argsFor); err != nil {
		t.Fatal(err)
	}
	want := "socks5h://primary.invalid:1080 probe\nsocks5h://fallback.invalid:1080 probe\nsocks5h://fallback.invalid:1080 cache"
	if got := strings.TrimSpace(string(mustReadFile(t, attempts))); got != want {
		t.Fatalf("attempts:\n%s", got)
	}
}

func TestYandexProbeIncidentRoutes(t *testing.T) {
	const track = "https://music.yandex.ru/album/43985983/track/153256614"
	for _, tc := range []struct {
		name, failUntil, want string
		success               bool
	}{
		{"fallback", "1", "primary fallback", true},
		{"reconnect", "2", "primary fallback primary", true},
		{"persistent", "3", "primary fallback primary", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin, cookies, logPath := filepath.Join(dir, "yt-dlp"), filepath.Join(dir, "cookies"), filepath.Join(dir, "attempts")
			t.Setenv("Y_TEST_ATTEMPTS", logPath)
			t.Setenv("Y_TEST_FAILURES", tc.failUntil)
			script := `#!/bin/sh
while [ "$#" -gt 0 ]; do
 if [ "$1" = --proxy ]; then shift; proxy=$1; fi
 shift
done
case "$proxy" in
 *primary.invalid*) echo primary ;;
 *fallback.invalid*) echo fallback ;;
 *) echo unknown ;;
esac >> "$Y_TEST_ATTEMPTS"
attempt=$(wc -l < "$Y_TEST_ATTEMPTS")
if [ "$attempt" -le "$Y_TEST_FAILURES" ]; then
 if [ "$attempt" = 1 ]; then
   echo 'ERROR: [yandexmusic:track] 153256614: [Errno 104] Connection reset by peer' >&2
 else
   echo 'ERROR: [yandexmusic:track] 153256614: _ssl.c:975: The handshake operation timed out' >&2
 fi
 echo null
 exit 0
fi
echo '{"id":"153256614","title":"Track","duration":193,"extractor":"yandexmusic:track"}'
`
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cookies, []byte("# Netscape HTTP Cookie File\n.yandex.ru\tTRUE\t/\tTRUE\t2147483647\tSession_id\tvalue\n"), 0600); err != nil {
				t.Fatal(err)
			}
			d := &downloader{bin: bin, downloadDir: dir, yandexCookiesFile: cookies, probeCache: newProbeJSONCache(), yandexSingleProxy: &url.URL{Scheme: "socks5h", Host: "primary.invalid:1080"}, yandexFallbackProxy: &url.URL{Scheme: "socks5h", Host: "fallback.invalid:1080"}}
			_, err := d.preview(t.Context(), track)
			if (err == nil) != tc.success {
				t.Fatalf("preview err=%v", err)
			}
			if got := strings.Join(strings.Fields(string(mustReadFile(t, logPath))), " "); got != tc.want {
				t.Fatalf("routes %q", got)
			}
			entry := d.probeCache.getEntry(track)
			if entry.fallback != (tc.name == "fallback") || (len(entry.raw) > 0) != tc.success {
				t.Fatal("wrong signed URL route")
			}
		})
	}
}
