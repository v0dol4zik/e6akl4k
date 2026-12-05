package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVKCoverHostAllowlist(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://sun.userapi.com/cover.jpg":    true,
		"https://sun.vkuserphoto.ru/img":       true,
		"https://userapi.com.example.test/img": false,
		"https://userapi.com:443/img":          false,
		"https://userapi.com@127.0.0.1/img":    false,
		"https://name@userapi.com/img":         false,
		"http://userapi.com/img":               false,
	} {
		u, err := url.Parse(raw)
		if err != nil || allowedVKCoverURL(u) != want {
			t.Errorf("%s: want %v", raw, want)
		}
	}
}

func TestVKAttachReadyCover(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires ffmpeg")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires ffprobe")
	}
	path := filepath.Join(t.TempDir(), "audio.mp3")
	if out, err := exec.Command(ffmpeg, "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=445:duration=1", "-metadata", "title=Cover test", path).CombinedOutput(); err != nil {
		t.Fatalf("create fixture: %v %s", err, out)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pic := image.NewUniform(color.RGBA{63, 127, 200, 255})
	frame := image.NewRGBA(image.Rect(0, 0, 24, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 24; x++ {
			frame.Set(x, y, pic.At(x, y))
		}
	}
	var cover bytes.Buffer
	if err := jpeg.Encode(&cover, frame, nil); err != nil {
		t.Fatal(err)
	}
	d := &downloader{ffmpegBin: ffmpeg, maxFileSize: int64(len(before))}
	c := make(chan []byte, 1)
	c <- cover.Bytes()
	d.attachReadyVKCover(context.Background(), path, c)
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("oversized attachment changed file: %v", err)
	}
	d.maxFileSize = 128 << 10
	d.attachReadyVKCover(context.Background(), path, c) // empty channel must not block
	c <- cover.Bytes()
	d.attachReadyVKCover(context.Background(), path, c)
	tags, err := exec.Command(ffprobe, "-v", "error", "-show_entries", "stream=codec_name:stream_disposition=attached_pic:format_tags=title", "-of", "compact", path).CombinedOutput()
	if err != nil || !strings.Contains(string(tags), "attached_pic=1") || !strings.Contains(string(tags), "codec_name=mp3") || !strings.Contains(string(tags), "title=Cover test") {
		t.Fatalf("attachment: %v\n%s", err, tags)
	}
}

func TestVKSinglePacingDoesNotAffectPlaylists(t *testing.T) {
	d := &downloader{downloadDir: t.TempDir(), vkSingleSleepMS: 1000}
	for raw, want := range map[string]string{"https://vk.ru/audio1_2": "1", "https://vk.ru/audio_playlist1_2": "2"} {
		args, cleanup, err := d.vkMusicExtractorArgs([]string{"--", raw})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		if !strings.Contains(strings.Join(args, " "), "--sleep-requests "+want+" ") {
			t.Errorf("%s got %v", raw, args)
		}
	}
}

func TestVKCachedCDNFallbackKeepsSignedInfo(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "manifest")
	traceFile := filepath.Join(t.TempDir(), "attempts")
	t.Setenv("VK_TEST_TRACE", traceFile)
	bin := filepath.Join(t.TempDir(), "yt-dlp")
	script := `#!/bin/sh
while [ "$#" -gt 0 ]; do
 case "$1" in
  --test-manifest) manifest="$2"; shift ;;
  --proxy) proxy="$2"; shift ;;
  --load-info) info="$2"; shift ;;
  --cookies) exit 9 ;;
 esac
 shift
done
test -s "$info" || exit 8
printf '%s\n' "route:$proxy" >> "$VK_TEST_TRACE"
if [ -z "$proxy" ]; then
 printf 'partial' > "$(dirname "$manifest")/unfinished.mp3.part"
 echo 'ERROR: transport error' >&2
 exit 1
fi
test ! -e "$(dirname "$manifest")/unfinished.mp3.part" || exit 7
printf '%s\n' '{"id":"1_2","filepath":"track.mp3"}' > "$manifest"
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	const raw = "https://vk.ru/audio1_2"
	d := &downloader{bin: bin, vkProxy: &url.URL{Scheme: "socks5h", Host: "vk-relay.invalid:1080"}}
	argsFor := func(_ []int, _ string) []string { return []string{"--test-manifest", manifest, "--", raw} }
	_, err := d.runProbeJSONDownload(context.Background(), []byte(`{"id":"1_2"}`), raw, argsFor, dir, manifest, []int{1}, false, nil, 1)
	if err != nil || !probeJSONDownloaded(manifest) {
		t.Fatalf("fallback download: %v", err)
	}
	got, err := os.ReadFile(traceFile)
	if err != nil || string(got) != "route:\nroute:socks5h://vk-relay.invalid:1080\n" {
		t.Fatalf("routes %q: %v", got, err)
	}
}
