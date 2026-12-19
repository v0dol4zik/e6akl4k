package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"musicbot/src/internal/locale"
)

func TestVKVideoDirectLinks(t *testing.T) {
	for _, raw := range []string{
		"https://vk.ru/clip-12_34?list=abcdef", "https://vk.com/video-12_34",
		"https://m.vk.com/clip-12_34/", "https://vkvideo.ru/video-12_34?t=123",
		"https://m.vkvideo.ru/video-12_34", "http://www.vk.ru/clip-12_34#time",
	} {
		if detectURL(raw) != raw || vkVideoID(raw) != "-12_34" {
			t.Errorf("unrecognized direct link: %s", raw)
		}
		if _, ok := parseVKMusicURL(raw); ok || singleSourceURL(raw) {
			t.Error("VK video was mistaken for a single music track")
		}
	}
	for _, raw := range []string{
		"https://vk.ru.evil.org/video1_2", "https://vk.ru@evil.org/video1_2", "https://me@vk.ru/video1_2",
		"https://evil.vk.com/video1_2", "https://vk.ru:443/clip1_2", "ftp://vk.com/video1_2",
		"https://vk.ru/audio1_2", "https://vk.ru/wall1_2?z=video1_2", "https://vk.ru/clip1_2/next",
		"https://vk.ru/video1_0", "https://vk.ru/clip%31_2", "https://vk.ru/video-1_9223372036854775808",
		"https://vk.ru/video1_2_secret", "https://vk.ru/video_ext.php?oid=1&id=2", "https://vkvideo.ru/clip0_2",
	} {
		if vkVideoID(raw) != "" {
			t.Errorf("bad session target: %s", raw)
		}
	}
	if detectURL("https://vkvideo.ru/unrelated") != "" || detectURL("https://vkvideo.ru/video1_2") == "" {
		t.Fatal("vkvideo.ru must only accept direct links")
	}
	if got := safeTraceURL("https://vk.ru/clip1_2?list=secret#secret"); got != "https://vk.ru/clip1_2" {
		t.Fatal("VK share parameters leaked into diagnostics")
	}
}

// Exercise the real yt-dlp command plumbing, including --ignore-errors, without
// network, a browser session or production credentials.
func TestVKVideoGuestThenSession(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "yt-dlp")
	log := filepath.Join(dir, "calls")
	t.Setenv("CALLS", log)
	const script = `#!/bin/sh
set -eu
jar= dir= proxy= ie=
while [ $# -gt 0 ]; do
 case "$1" in
   --cookies) jar=$2; shift;;
   --proxy) proxy=$2; shift;;
   --use-extractors) ie=$2; shift;;
   --plugin-dirs) dir=$2; shift;;
   --) shift; break;;
 esac
 shift
done
if [ -z "$jar" ]; then
 test -z "$proxy$ie$dir"
 echo guest >> "$CALLS"
 case "$1" in
   */clip12_34*) echo 'ERROR: [vk] Video only available to signed-in users' >&2; echo null; exit 0;;
   */clip12_35*) echo 'ERROR: [vk] private video' >&2; exit 1;;
 esac
else
 test "$1" = 'https://vk.ru/video12_34'
 test "$proxy" = socks5h://vk-proxy:1080
 test "$ie" = vk_video
 test -f "$dir/e6akl4k/yt_dlp_plugins/extractor/vk_music.py"
 grep -q vk-fixture "$jar"
 if grep -q unrelated "$jar";then exit 2;fi
 echo session >> "$CALLS"
fi
echo '{"id":"12_34","duration":12,"title":"Clip","extractor":"vk_video","url":"https://cdn.invalid/?secret","cookies":"not-to-be-cached"}'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	proxy, _ := url.Parse("socks5h://vk-proxy:1080")
	d := &downloader{bin: bin, downloadDir: t.TempDir(), vkProxy: proxy, vkCookiesFile: filepath.Join(dir, "vk.txt"), cookiesFile: dir, probeCache: newProbeJSONCache()}
	ctx := context.Background()
	if _, err := d.preview(ctx, "https://vk.ru/video12_36"); err != nil {
		t.Fatalf("public link needs no jar: %v", err)
	}
	if _, err := d.preview(ctx, "https://vk.ru/clip12_35"); err == nil || err.Error() != vkVideoPrivate.Error() {
		t.Fatalf("unexpected private result: %v", err)
	}
	const raw = "https://vk.ru/clip12_34?list=abcdef"
	if _, err := d.preview(ctx, raw); err == nil || err.Error() != vkVideoSession.Error() {
		t.Fatalf("missing session: %v", err)
	}
	if err := os.WriteFile(d.vkCookiesFile, []byte("# Netscape HTTP Cookie File\n.vk.ru\tTRUE\t/\tTRUE\t0\tremixsid\tvk-fixture\n.youtube.com\tTRUE\t/\tTRUE\t0\tSID\tunrelated\n"), 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := d.preview(ctx, raw)
	if err != nil || preview.Title != "Clip" || !previewCanSkipProbe(raw, preview) || previewCanSkipProbe("https://vk.ru/video12_35", preview) {
		t.Fatalf("invalid signed preview: %v", err)
	}
	if d.freshProbeJSON(raw) != nil || preview.probe.URL != "" || trackFingerprint(preview.Artist, preview.Title) != "" {
		t.Fatal("cached signed video JSON")
	}
	_, _, err = d.runWithProgress(ctx, []string{"--", raw}, filepath.Join(dir, "progress"), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(log)
	if err != nil || string(calls) != "guest\nguest\nguest\nguest\nsession\nguest\nsession\n" {
		t.Fatalf("unexpected attempts: %q, err=%v", calls, err)
	}
	if entries, err := os.ReadDir(d.downloadDir); err != nil || len(entries) != 0 {
		t.Fatal("temporary VK session or plugin was retained")
	}
}

func TestVKVideoErrorPrivacyAndLocales(t *testing.T) {
	for _, tc := range []struct {
		stderr string
		want   vkVideoError
		class  string
	}{
		{"ERROR: [vk] Video only available to signed-in users", vkVideoLogin, errorClassReal},
		{"ERROR: [vk] This video is only available for registered users. Use --cookies", vkVideoLogin, errorClassReal},
		{"ERROR: [vk] Video -123_456 is only available for registered users, use --username", vkVideoLogin, errorClassReal},
		{"ERROR: [other] Video only available to signed-in users", vkVideoFailed, errorClassReal},
		{"ERROR: [vk] HTTP Error 403: Forbidden", vkVideoFailed, errorClassReal},
		{"ERROR: [vk_video] vk_video:private", vkVideoPrivate, errorClassExpected},
		{"ERROR: [vk] This video has been deleted", vkVideoDeleted, errorClassExpected},
		{"ERROR: vk_video:session", vkVideoSession, errorClassReal},
		{"ERROR: vk_video:unavailable", vkVideoUnavailable, errorClassExpected},
		{"ERROR: HTTP Error 403: Forbidden", vkVideoFailed, errorClassReal},
		{"ERROR: Invalid Netscape cookie row", vkVideoFailed, errorClassReal},
	} {
		msg, err := vkVideoProcessError(tc.stderr+"\nprivate-token https://host/?s=secret", errors.New("raw error"))
		if !errors.Is(err, tc.want) || msg != tc.want.Error() || strings.Contains(msg, "secret") {
			t.Errorf("unexpected safe error %q: %v", msg, err)
		}
		if classifyErrorReport("preview", msg) != tc.class {
			t.Errorf("wrong class for %q", msg)
		}
		for _, lang := range []string{"ru", "en"} {
			if got := previewErrorText("https://vk.ru/video1_2", err, lang); !strings.Contains(got, locale.Text(string(tc.want), lang)) {
				t.Errorf("wrong preview locale: %q", got)
			}
		}
	}
	if _, err := vkVideoProcessError("ERROR: [vk] Video only available to signed-in users", context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation")
	}
	if msg, err := vkVideoProcessError("WARNING: secret", nil); err != nil || msg != "" {
		t.Fatal("unexpected log on successful attempt")
	}
}

func TestVKVideoInlineRechecksBeforeCache(t *testing.T) {
	const raw = "https://vk.ru/clip12_34?list=secret"
	const script = `#!/bin/sh
case " $* " in
 *' --cookies '*)
   echo session >> "$CALLS"
   if [ "$ALLOW" = yes ]; then
     echo '{"id":"12_34","duration":12,"title":"Clip","extractor":"vk_video"}'
   else
     echo 'ERROR: [vk_video] vk_video:private' >&2; exit 1
   fi;;
 *) echo guest >> "$CALLS"; echo 'ERROR: [vk] Video only available to signed-in users' >&2; exit 1;;
esac
`
	for _, allow := range []string{"no", "yes"} {
		t.Run(allow, func(t *testing.T) {
			h := newInlineHarness(t)
			d := h.app.downloader
			log := filepath.Join(t.TempDir(), "log")
			t.Setenv("CALLS", log)
			t.Setenv("ALLOW", allow)
			if err := os.WriteFile(d.bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			d.vkCookiesFile = filepath.Join(t.TempDir(), "vk.txt")
			if err := os.WriteFile(d.vkCookiesFile, []byte(".vk.ru\tTRUE\t/\tTRUE\t0\tremixsid\tfixture\n"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{downloadIdentity(raw, inlineFormat, inlineQuality), inlineCacheKey(raw, "vk_video", "12_34")} {
				if err := h.state.putCachedAudio(context.Background(), cachedAudio{Key: key, FileID: "old-file", Title: "old title", Format: inlineFormat, Quality: inlineQuality}); err != nil {
					t.Fatal(err)
				}
			}
			h.app.handleInlineQuery(inlineQuery(raw))
			results, _ := inlineAnswer(t, h)
			if len(results) != 1 || results[0]["type"] != "article" || results[0]["title"] != "VK · 12_34" {
				t.Fatalf("unexpected result: %#v", results)
			}
			if calls, _ := os.ReadFile(log); string(calls) != "guest\n" {
				t.Fatalf("inline query started a session: %q", calls)
			}
			id := results[0]["id"].(string)
			candidate, ok := h.app.inline.takeCandidate(id, 10, 1)
			if !ok || !candidate.deferredVK || candidate.CacheKey != "" {
				t.Fatal("cache hit before authorization")
			}
			chooseInline(t, h, candidate)
			if calls, _ := os.ReadFile(log); string(calls) != "guest\nguest\nsession\n" {
				t.Fatalf("missing fresh permission check: %q", calls)
			}
			var sent, refused bool
			for _, c := range h.snapshot() {
				sent = sent || c.method == "editMessageMedia" || c.method == "sendAudio"
				refused = refused || strings.Contains(c.text, locale.Text(string(vkVideoPrivate), "en"))
			}
			if sent != (allow == "yes") || sent == refused {
				t.Fatalf("sent=%t refused=%t", sent, refused)
			}
		})
	}
}

func TestVKVideoCanceledGuestDoesNotOpenSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &downloader{downloadDir: t.TempDir()}
	_, _, err := d.runVKVideo(ctx, []string{"--", "https://vk.com/video1_2"}, "1_2", func(_ []string) ([]byte, string, error) {
		cancel()
		return nil, "", vkVideoLogin
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected cancellation: %v", err)
	}
}
