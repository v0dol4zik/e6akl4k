package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDownloadRangeSelectsOnlyRequestedPlaylistItems(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-yt-dlp")
	countFile := filepath.Join(dir, "probe-count")
	entries := make([]string, 30)
	for i := range entries {
		entries[i] = fmt.Sprintf(`{"_type":"url","ie_key":"Youtube","id":"id%d","url":"https://www.youtube.com/watch?v=id%d","title":"Track %d","duration":60}`, i+1, i+1, i+1)
	}
	// A full probe of the playlist would open every video; only the flat listing is answered.
	script := `#!/bin/sh
count_file="` + countFile + `"
case " $* " in
  *" --simulate "*) printf 'probe\n' >> "$count_file" ;;
esac
case " $* " in
  *" --simulate "*" --flat-playlist "*|*" --flat-playlist "*" --simulate "*) printf '%s' '{"_type":"playlist","title":"List","entries":[` + strings.Join(entries, ",") + `]}' ; exit 0 ;;
  *" --simulate "*) exit 1 ;;
esac
dir=''; manifest=''; progress=''; items=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --paths) dir="$2"; shift 2 ;;
    --playlist-items) items="$2"; shift 2 ;;
    --print-to-file)
      template="$2"; output="$3"
      case "$template" in after_move:*) manifest="$output" ;; before_dl:*) progress="$output" ;; esac
      shift 3 ;;
    *) shift ;;
  esac
done
oldifs="$IFS"; IFS=,
for item in $items; do
  path="$dir/$(printf '%06d' "$item")_id$item.mp3"
  printf 'audio' > "$path"
  printf '%s\n' "$item" >> "$progress"
  printf '{"id":"id%s","title":"Track %s","uploader":"Artist %s","duration":61,"playlist_index":%s,"filepath":"%s","extractor":"youtube","webpage_url":"https://www.youtube.com/watch?v=id%s"}\n' "$item" "$item" "$item" "$item" "$path" "$item" >> "$manifest"
done
IFS="$oldifs"
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	d := downloader{bin: bin, downloadDir: dir, maxFileSize: maxFileSize, maxPlaylistTracks: 75}
	preview, err := d.preview(context.Background(), "https://youtube.com/playlist?list=x")
	if err != nil {
		t.Fatal(err)
	}
	results, err := d.downloadRangeWithPreview(context.Background(), preview.URL, "mp3", "320", 11, 20, preview, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if len(results) > 0 {
			d.clearSession(results[0].Session)
		}
	}()
	if len(results) != 10 {
		t.Fatalf("results=%d", len(results))
	}
	if results[0].Title != "Track 11" || results[9].Title != "Track 20" {
		t.Fatalf("range=%q..%q", results[0].Title, results[9].Title)
	}
	if results[0].CacheKey != "youtube:id11:mp3:320" {
		t.Fatalf("cache key=%q", results[0].CacheKey)
	}
	if got := strings.Count(string(mustReadFile(t, countFile)), "probe\n"); got != 2 {
		t.Fatalf("playlist probe calls=%d, want 2", got)
	}
	// The flat entry has no artist; the downloaded track's metadata replaces it.
	if results[0].Artist != "Artist 11" || results[0].DurationSeconds != 61 || results[0].URL != "https://www.youtube.com/watch?v=id11" {
		t.Fatalf("metadata=%+v", results[0])
	}
}

func TestDownloadRangeReusesSingleTrackPreview(t *testing.T) {
	for _, tc := range []struct {
		name       string
		url        string
		change     func(*mediaPreview)
		wantProbes string
		maxSize    int64
		tooLarge   bool
	}{
		{name: "same video", wantProbes: "1"},
		{name: "short URL", url: "https://youtu.be/abcdefghijk?si=test", wantProbes: "1"},
		{name: "music URL", url: "https://music.youtube.com/watch?v=abcdefghijk", wantProbes: "1"},
		{name: "different video", url: "https://www.youtube.com/watch?v=lmnopqrstuv", wantProbes: "2"},
		{name: "added playlist", url: "https://www.youtube.com/watch?v=abcdefghijk&list=PLtest", wantProbes: "2"},
		{name: "different preview URL", change: func(p *mediaPreview) { p.URL = "https://youtu.be/lmnopqrstuv" }, wantProbes: "2"},
		{name: "different metadata ID", change: func(p *mediaPreview) { p.probe.ID = "lmnopqrstuv" }, wantProbes: "2"},
		{name: "unknown duration", change: func(p *mediaPreview) { p.probe.Duration = 0 }, wantProbes: "2"},
		{name: "live stream", change: func(p *mediaPreview) { p.probe.IsLive = true }, wantProbes: "2"},
		{name: "upcoming stream", change: func(p *mediaPreview) { p.probe.LiveStatus = "is_upcoming" }, wantProbes: "2"},
		{name: "old preview", change: func(p *mediaPreview) { p.probedAt = time.Now().Add(-time.Hour) }, wantProbes: "2"},
		{name: "no timestamp", change: func(p *mediaPreview) { p.probedAt = time.Time{} }, wantProbes: "2"},
		{name: "future timestamp", change: func(p *mediaPreview) { p.probedAt = time.Now().Add(time.Hour) }, wantProbes: "2"},
		{name: "no probe", change: func(p *mediaPreview) { p.probe = nil }, wantProbes: "2"},
		{name: "other extractor", change: func(p *mediaPreview) { p.Extractor, p.probe.Extractor = "soundcloud", "soundcloud" }, wantProbes: "2"},
		{name: "size limit", wantProbes: "1", maxSize: 1024 * 1024, tooLarge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "fake-yt-dlp")
			countFile := filepath.Join(dir, "probe-count")
			script := `#!/bin/sh
count_file="` + countFile + `"
id=abcdefghijk
case "$*" in *lmnopqrstuv*) id=lmnopqrstuv ;; esac
case " $* " in
  *" --simulate "*)
    count=0
    if [ -f "$count_file" ]; then count=$(cat "$count_file"); fi
    printf '%s' "$((count + 1))" > "$count_file"
    printf '{"id":"%s","title":"Preview title","uploader":"Preview artist","duration":300,"extractor":"youtube","webpage_url":"https://www.youtube.com/watch?v=%s"}' "$id" "$id"
    exit 0
    ;;
esac
dir=''; manifest=''; progress=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --paths) dir="$2"; shift 2 ;;
    --print-to-file)
      template="$2"; output="$3"
      case "$template" in after_move:*) manifest="$output" ;; before_dl:*) progress="$output" ;; esac
      shift 3 ;;
    *) shift ;;
  esac
done
path="$dir/track.mp3"
printf 'audio' > "$path"
printf '1\n' > "$progress"
printf '{"id":"%s","title":"Downloaded title","uploader":"Downloaded artist","duration":301,"filepath":"%s","ext":"mp3","extractor":"youtube","webpage_url":"https://www.youtube.com/watch?v=%s"}\n' "$id" "$path" "$id" > "$manifest"
`
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			d := downloader{bin: bin, downloadDir: dir, maxFileSize: maxFileSize}
			preview, err := d.preview(context.Background(), "https://www.youtube.com/watch?v=abcdefghijk")
			if err != nil {
				t.Fatal(err)
			}
			if tc.change != nil {
				tc.change(&preview)
			}
			if tc.maxSize > 0 {
				d.maxFileSize = tc.maxSize
			}
			rawURL := firstNonEmpty(tc.url, "https://www.youtube.com/watch?v=abcdefghijk")
			results, err := d.downloadRangeWithPreview(context.Background(), rawURL, "mp3", "320", 0, 0, preview, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer d.clearSessions(results)
			if got := strings.TrimSpace(string(mustReadFile(t, countFile))); got != tc.wantProbes {
				t.Fatalf("probe calls=%s, want %s", got, tc.wantProbes)
			}
			if tc.tooLarge {
				if len(results) != 1 || !results[0].TooLarge || results[0].FilePath != "" || results[0].Size <= d.maxFileSize {
					t.Fatalf("size limit bypassed: %+v", results)
				}
				return
			}
			if len(results) != 1 || results[0].Error != "" || results[0].Title != "Downloaded title" || results[0].DurationSeconds != 301 {
				t.Fatalf("results=%+v", results)
			}
			wantID, _ := youtubeLinkTarget(rawURL)
			if results[0].CacheKey != "youtube:"+wantID+":mp3:320" {
				t.Fatalf("wrong video cache key: %q", results[0].CacheKey)
			}
		})
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPreviewListsPlaylistFlat(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-yt-dlp")
	script := `#!/bin/sh
case " $* " in
  *" --flat-playlist "*) printf '%s' '{"_type":"playlist","title":"List","entries":[{"_type":"url","ie_key":"Youtube","id":"a","title":"A","duration":100},{"_type":"url","ie_key":"Youtube","id":"b","title":"B","duration":50}]}' ;;
  *) sleep 5 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	d := downloader{bin: bin, downloadDir: dir, maxFileSize: maxFileSize}
	preview, err := d.preview(context.Background(), "https://www.youtube.com/playlist?list=x")
	if err != nil {
		t.Fatal(err)
	}
	if !preview.IsPlaylist || preview.TrackCount != 2 || preview.DurationSeconds != 150 || len(preview.Tracks) != 2 {
		t.Fatalf("preview=%+v", preview)
	}
	if preview.probe != nil {
		t.Fatal("playlist preview retained the probe entry tree")
	}
}

func TestMaxDurationFor(t *testing.T) {
	d := downloader{maxFileSize: maxFileSize}
	tests := map[string]int{
		// Constant-bitrate MP3 is checked exactly, the rest with sizePrecheckSlack.
		"mp3:128":   3125,
		"mp3:320":   1250,
		"mp3:best":  1963,
		"m4a:best":  1209,
		"ogg:best":  3318,
		"flac:best": 520,
	}
	for key, want := range tests {
		parts := strings.SplitN(key, ":", 2)
		if got := d.maxDurationFor(parts[0], parts[1]); got != want {
			t.Errorf("maxDurationFor(%q, %q) = %d, want %d", parts[0], parts[1], got, want)
		}
	}
}

func TestAudioFormatArgs(t *testing.T) {
	tests := []struct {
		format  string
		quality string
		want    []string
	}{
		{"mp3", "best", []string{"--audio-format", "mp3", "--audio-quality", "0"}},
		{"mp3", "320", []string{"--audio-format", "mp3", "--audio-quality", "320K"}},
		{"flac", "best", []string{"--audio-format", "flac", "--postprocessor-args", "ExtractAudio:-sample_fmt s16"}},
		{"ogg", "best", []string{"--audio-format", "vorbis", "--audio-quality", "5"}},
	}
	for _, test := range tests {
		if got := audioFormatArgs(test.format, test.quality); !reflect.DeepEqual(got, test.want) {
			t.Errorf("audioFormatArgs(%q, %q) = %#v, want %#v", test.format, test.quality, got, test.want)
		}
	}
}

func TestYTDLPNetworkArgsAreConfigurable(t *testing.T) {
	d := downloader{}
	defaults := d.commonArgs()
	if !containsArgPair(defaults, "--concurrent-fragments", "4") || containsArg(defaults, "--sleep-requests") || containsArg(defaults, "--plugin-dirs") ||
		strings.Contains(strings.Join(defaults, " "), "youtubepot") {
		t.Fatalf("default args=%q", defaults)
	}
	d.ytdlpFragments = 8
	d.ytdlpSleepRequests = 2
	d.potProviderURL = "http://bgutil-pot:4416"
	d.pluginDir = ytdlpPluginDir
	configured := d.commonArgs()
	if !containsArgPair(configured, "--concurrent-fragments", "8") || !containsArgPair(configured, "--sleep-requests", "2") ||
		!containsArgPair(configured, "--plugin-dirs", "/opt/yt-dlp-plugins") ||
		!containsArgPair(configured, "--extractor-args", "youtubepot-bgutilhttp:base_url=http://bgutil-pot:4416") ||
		!containsArgPair(configured, "--extractor-args", "vk:force_mobile=1") {
		t.Fatalf("configured args=%q", configured)
	}
}

func containsArg(args []string, value string) bool {
	for _, arg := range args {
		if arg == value {
			return true
		}
	}
	return false
}

func containsArgPair(args []string, key, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestBestErrorLine(t *testing.T) {
	message := "WARNING: transient warning\nERROR: actual failure"
	if got := bestErrorLine(message); got != "ERROR: actual failure" {
		t.Fatalf("bestErrorLine() = %q", got)
	}
}

func TestValidAudioPathStaysInsideSession(t *testing.T) {
	root := t.TempDir()
	session := filepath.Join(root, "session")
	if err := os.Mkdir(session, 0o700); err != nil {
		t.Fatal(err)
	}
	audio := filepath.Join(session, "track.mp3")
	outside := filepath.Join(root, "outside.mp3")
	for _, path := range []string{audio, outside} {
		if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d := downloader{}
	if _, ok := d.validAudioPath(session, audio); !ok {
		t.Fatal("audio inside the session was rejected")
	}
	if _, ok := d.validAudioPath(session, outside); ok {
		t.Fatal("audio outside the session was accepted")
	}
}

func TestProgressLineCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.jsonl")
	content := "{\"id\":\"one\"}\n\n   \n{\"id\":\"two\"}\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := progressLineCount(path); got != 2 {
		t.Fatalf("progressLineCount() = %d, want 2", got)
	}
}

func TestOperationsUseIsolatedCookieSnapshot(t *testing.T) {
	dir := t.TempDir()
	cookies := filepath.Join(dir, "cookies.txt")
	if err := os.WriteFile(cookies, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &downloader{downloadDir: dir, cookiesFile: cookies}
	if _, err := d.readCookieSnapshot(); err != nil {
		t.Fatal(err)
	}
	first, clearFirst, err := d.isolatedCookieFile()
	if err != nil {
		t.Fatal(err)
	}
	defer clearFirst()
	if err := os.WriteFile(cookies, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, cleanup, err := d.isolatedCookieFile()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	data, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "changed" || snapshot == cookies {
		t.Fatalf("snapshot=%q content=%q", snapshot, data)
	}
	if original, err := os.ReadFile(first); err != nil || string(original) != "original" {
		t.Fatalf("replacement changed an in-flight copy: %q, %v", original, err)
	}
}

func TestArgsBeforeSeparator(t *testing.T) {
	got := argsBeforeSeparator([]string{"--format", "audio", "--", "https://example.test"}, "--cookies", "snapshot.txt")
	want := []string{"--format", "audio", "--cookies", "snapshot.txt", "--", "https://example.test"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("args=%#v, want %#v", got, want)
	}
}

func TestSearchLookupUsesYouTube(t *testing.T) {
	youtubeBin := filepath.Join(t.TempDir(), "fake-yt-dlp")
	script := `#!/bin/sh
printf '%s' '{"entries":[{"id":"youtube-id","title":"Track","uploader":"Artist","duration":185,"url":"youtube-id"}]}'
`
	if err := os.WriteFile(youtubeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	d := &downloader{bin: youtubeBin}
	candidates, err := newApp(t.Context(), nil, d).runRankedLookup(t.Context(), "Artist Track", 185)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidates=%#v", candidates)
	}
	got := candidates[0]
	if got.Extractor != "youtube" || got.SourceID != "youtube-id" || got.URL != "https://www.youtube.com/watch?v=youtube-id" || got.CacheKey != "youtube:youtube-id:mp3:320" || got.Duration != "3:05" {
		t.Fatalf("candidate=%#v", got)
	}
	if got.Title != "Track" || got.Artist != "Artist" || got.Match != "exact" {
		t.Fatalf("candidate ranking=%#v", got)
	}
}

func TestCookieForbiddenRetryPredicate(t *testing.T) {
	ctx := context.Background()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	failed := errors.New("exit status 1")
	cases := []struct {
		name   string
		args   []string
		stderr string
		err    error
		ctx    context.Context
		want   bool
	}{
		{"youtube 403", []string{"-f", "best", "--", "https://www.youtube.com/watch?v=abc"}, "ERROR: unable to download video data: HTTP Error 403: Forbidden", failed, ctx, true},
		{"youtu.be 403", []string{"--", "https://youtu.be/abc"}, "HTTP Error 403: Forbidden", failed, ctx, true},
		{"ytsearch 403", []string{"--", "ytsearch5:test"}, "HTTP Error 403: Forbidden", failed, ctx, true},
		{"soundcloud 403", []string{"--", "https://soundcloud.com/a/b"}, "HTTP Error 403: Forbidden", failed, ctx, false},
		{"youtube other error", []string{"--", "https://youtu.be/abc"}, "ERROR: Video unavailable", failed, ctx, false},
		{"no error", []string{"--", "https://youtu.be/abc"}, "HTTP Error 403: Forbidden", nil, ctx, false},
		{"cancelled", []string{"--", "https://youtu.be/abc"}, "HTTP Error 403: Forbidden", failed, cancelled, false},
		{"no separator", []string{"https://youtu.be/abc"}, "HTTP Error 403: Forbidden", failed, ctx, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cookieForbiddenRetry(tc.args, tc.stderr, tc.err, tc.ctx); got != tc.want {
				t.Fatalf("cookieForbiddenRetry=%v, want %v", got, tc.want)
			}
		})
	}
}

// TestYouTube403RetriesWithoutCookies uses a fake yt-dlp that fails with 403 whenever --cookies is
// passed and succeeds otherwise, mirroring a SABR-bound cookie session.
func TestYouTube403RetriesWithoutCookies(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "yt-dlp")
	calls := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + calls + "\n" +
		"for a in \"$@\"; do if [ \"$a\" = \"--cookies\" ]; then echo 'ERROR: unable to download video data: HTTP Error 403: Forbidden' >&2; exit 1; fi; done\n" +
		"echo '{\"id\":\"abc\",\"title\":\"ok\"}'\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cookies := filepath.Join(dir, "cookies.txt")
	if err := os.WriteFile(cookies, []byte("# Netscape HTTP Cookie File\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &downloader{bin: fake, downloadDir: dir, cookiesFile: cookies}
	if _, err := d.readCookieSnapshot(); err != nil {
		t.Fatal(err)
	}

	stdout, _, err := d.run(context.Background(), "--dump-single-json", "--", "https://www.youtube.com/watch?v=abc")
	if err != nil {
		t.Fatalf("run must succeed after the no-cookies retry: %v", err)
	}
	if !strings.Contains(string(stdout), `"id":"abc"`) {
		t.Fatalf("unexpected stdout: %q", stdout)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "--cookies") || strings.Contains(lines[1], "--cookies") {
		t.Fatalf("expected one call with cookies then one without, got %q", lines)
	}

	// A non-YouTube 403 must not trigger the retry.
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.run(context.Background(), "--", "https://soundcloud.com/a/b"); err == nil {
		t.Fatal("soundcloud 403 must stay an error")
	}
	data, _ = os.ReadFile(calls)
	if got := len(strings.Split(strings.TrimSpace(string(data)), "\n")); got != 1 {
		t.Fatalf("non-YouTube 403 must not retry, calls=%d", got)
	}

}

// TestYouTubeDownloadOrder covers runDownload: a YouTube download starts without cookies, retries
// only the failed items, once without cookies after a 403 and then with cookies when YouTube asks
// to sign in.
func TestYouTubeDownloadOrder(t *testing.T) {
	const (
		forbidden = "ERROR: unable to download video data: HTTP Error 403: Forbidden"
		signIn    = "ERROR: [youtube] abc: Sign in to confirm your age. Use --cookies for the authentication."
		noFormats = "ERROR: [youtube] abc: Requested format is not available. Use --list-formats for a list of available formats"
		reload    = "ERROR: [youtube] abc: The page needs to be reloaded."
		botCheck  = "ERROR: [youtube] abc: Sign in to confirm you're not a bot. Use --cookies-from-browser or --cookies for the authentication."
	)
	cases := []struct {
		name string
		// rules lines are "<cookies|anonymous> <attempt|any> <item> <stderr>": the item fails with
		// that stderr on the matching call; every other item downloads.
		rules      []string
		cookies    bool
		target     string
		selected   []int
		wantCalls  []string // "<cookies|anonymous> <items> <player clients>" per call
		wantFailed bool
		// alternateFirst is the remembered anonymous client order before and after the download.
		alternateFirst, wantAlternateFirst bool
		clients                            string
	}{
		{"anonymous works", nil, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 tv_simply"}, false, false, false, ""},
		{"sign in uses cookies", []string{"anonymous any 1 " + signIn}, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 tv_simply", "cookies 1 mweb"}, false, false, false, ""},
		{"sign in without cookies", []string{"anonymous any 1 " + signIn}, false, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 tv_simply"}, true, false, false, ""},
		{"anonymous 403 retried", []string{"anonymous 1 1 " + forbidden}, true, "https://www.youtube.com/watch?v=abc", []int{1}, []string{"anonymous 1 tv_simply", "anonymous 1 default"}, false, false, true, ""},
		{
			"sign in then media 403 with PO",
			[]string{"anonymous 1 1 " + botCheck, "anonymous 2 1 " + forbidden},
			true, "https://youtu.be/abc", []int{1},
			[]string{"anonymous 1 default", "anonymous 1 tv_simply", "cookies 1 mweb"}, false, false, false, "default",
		},
		{
			"sign in then media 403 without provider",
			[]string{"anonymous 1 1 " + botCheck, "anonymous 2 1 " + forbidden},
			true, "https://youtu.be/abc", []int{1},
			[]string{"anonymous 1 default", "anonymous 1 tv_simply"}, true, false, false, "default",
		},
		{
			"sign in then media 403 but no cookies with PO",
			[]string{"anonymous 1 1 " + botCheck, "anonymous 2 1 " + forbidden},
			false, "https://youtu.be/abc", []int{1},
			[]string{"anonymous 1 default", "anonymous 1 tv_simply"}, true, false, false, "default",
		},
		{
			"sign in then API 403 with PO",
			[]string{"anonymous 1 1 " + botCheck, "anonymous 2 1 ERROR: [youtube] HTTP Error 403: Forbidden"},
			true, "https://youtu.be/abc", []int{1},
			[]string{"anonymous 1 default", "anonymous 1 tv_simply"}, true, false, false, "default",
		},
		{
			"no formats then media 403 with PO",
			[]string{"anonymous 1 1 " + noFormats, "anonymous 2 1 " + forbidden},
			true, "https://youtu.be/abc", []int{1},
			[]string{"anonymous 1 default", "anonymous 1 tv_simply"}, true, false, false, "default",
		},
		{
			"do not transfer sign in across playlist entries with PO",
			[]string{"anonymous 1 1 " + botCheck, "anonymous 1 2 " + noFormats, "anonymous 2 2 " + forbidden},
			true, "https://www.youtube.com/playlist?list=x", []int{1, 2},
			[]string{"anonymous 1,2 default", "anonymous 1,2 tv_simply"}, true, false, false, "default",
		},
		{"media 403 twice with PO", []string{"anonymous any 1 " + forbidden}, true, "https://www.youtube.com/shorts/0fj0kbyCRjo", []int{1}, []string{"anonymous 1 default", "anonymous 1 tv_simply", "cookies 1 mweb"}, false, false, false, "default"},
		{"media 403 persistent with PO", []string{"anonymous any 1 " + forbidden, "cookies any 1 " + forbidden}, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 default", "anonymous 1 tv_simply", "cookies 1 mweb"}, true, false, false, "default"},
		{"DNS after retries", []string{"anonymous 1 1 ERROR: [Errno -2] Name or service not known. Giving up after 3 retries"}, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 default", "anonymous 1 default"}, false, false, false, "default"},
		{"persistent timeout", []string{"anonymous any 1 ERROR: The read operation timed out. Giving up after 3 retries"}, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 default", "anonymous 1 default"}, true, false, false, "default"},
		{"playlist unreachable", []string{"anonymous 1 2 ERROR: [Errno 101] Network is unreachable"}, false, "https://www.youtube.com/playlist?list=x", []int{1, 2}, []string{"anonymous 1,2 default", "anonymous 2 default"}, false, false, false, "default"},
		{"anonymous 403 twice", []string{"anonymous any 1 " + forbidden}, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 tv_simply", "anonymous 1 default"}, true, false, false, ""},
		{"no formats falls back to defaults", []string{"anonymous 1 1 " + noFormats}, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 tv_simply", "anonymous 1 default"}, false, false, true, ""},
		{"remembered defaults go first", nil, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 default"}, false, true, true, ""},
		{"bot check on defaults tries pinned clients", []string{"anonymous 1 1 " + botCheck}, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 default", "anonymous 1 tv_simply"}, false, true, false, ""},
		{
			"bot check after fallback uses cookies",
			[]string{"anonymous 1 1 " + reload, "anonymous 2 1 " + botCheck},
			true, "https://youtu.be/abc", []int{1},
			[]string{"anonymous 1 tv_simply", "anonymous 1 default", "cookies 1 mweb"}, false, false, false, "",
		},
		{"other error", []string{"anonymous any 1 ERROR: [youtube] abc: Video unavailable"}, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 tv_simply"}, true, false, false, ""},
		{"other site keeps cookies", nil, true, "https://soundcloud.com/a/b", []int{1}, []string{"cookies 1 default"}, false, false, false, ""},
		{"configured defaults go first", nil, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 default"}, false, false, false, "default"},
		{"configured defaults keep TV fallback", []string{"anonymous 1 1 " + forbidden}, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 default", "anonymous 1 tv_simply"}, false, false, true, "default"},
		{"remembered TV fallback goes first", nil, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 tv_simply"}, false, true, true, "default"},
		{"TV fallback returns to defaults", []string{"anonymous 1 1 " + botCheck}, true, "https://youtu.be/abc", []int{1}, []string{"anonymous 1 tv_simply", "anonymous 1 default"}, false, true, false, "default"},
		{
			"playlist retries only failed items",
			[]string{"anonymous 1 3 " + forbidden, "anonymous any 5 " + signIn},
			true, "https://www.youtube.com/playlist?list=x", []int{2, 3, 5},
			[]string{"anonymous 2,3,5 tv_simply", "anonymous 3,5 default", "cookies 5 mweb"}, false, false, false, "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls.log")
			rules := filepath.Join(dir, "rules")
			if err := os.WriteFile(rules, []byte(strings.Join(tc.rules, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
mode=anonymous; dir=''; manifest=''; progress=''; items=1; clients=default
while [ "$#" -gt 0 ]; do
  case "$1" in
    --cookies) mode=cookies; shift 2 ;;
    --extractor-args)
      case "$2" in youtube:player_client=*) clients="${2#youtube:player_client=}" ;; esac
      shift 2 ;;
    --paths) dir="$2"; shift 2 ;;
    --playlist-items) items="$2"; shift 2 ;;
    --print-to-file)
      case "$2" in after_move:*) manifest="$3" ;; before_dl:*) progress="$3" ;; esac
      shift 3 ;;
    *) shift ;;
  esac
done
echo "$mode $items $clients" >> ` + calls + `
n=$(grep -c "^$mode " ` + calls + `)
status=0
oldifs="$IFS"; IFS=,
for item in $items; do
  printf '%s\n' "$item" >> "$progress"
  message=$(grep -E "^$mode ($n|any) $item " ` + rules + ` | cut -d' ' -f4-)
  if [ -n "$message" ]; then echo "$message" >&2; status=1; continue; fi
  path="$dir/$item.mp3"
  printf 'audio' > "$path"
  printf '{"id":"id%s","playlist_index":%s,"filepath":"%s"}\n' "$item" "$item" "$path" >> "$manifest"
done
IFS="$oldifs"
exit $status
`
			fake := filepath.Join(dir, "yt-dlp")
			if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			d := &downloader{bin: fake, downloadDir: dir, youtubeClients: firstNonEmpty(tc.clients, "tv_simply"), youtubeCookieClients: "mweb"}
			if strings.HasSuffix(tc.name, "with PO") {
				d.potProviderURL = "http://provider.invalid"
			}
			d.youtubeAlternateFirst.Store(tc.alternateFirst)
			if tc.cookies {
				d.cookiesFile = filepath.Join(dir, "cookies.txt")
				if err := os.WriteFile(d.cookiesFile, []byte("# Netscape HTTP Cookie File\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := d.readCookieSnapshot(); err != nil {
					t.Fatal(err)
				}
			}
			session := filepath.Join(dir, "session")
			if err := os.Mkdir(session, 0o700); err != nil {
				t.Fatal(err)
			}
			manifest := filepath.Join(session, "manifest.jsonl")
			playlist := len(tc.selected) > 1
			var reported []int
			progress := func(completed, total int) { reported = append(reported, completed) }
			_, err := d.runDownload(context.Background(), tc.target, "mp3", "best", session, manifest, tc.selected, playlist, progress, len(tc.selected))
			if (err != nil) != tc.wantFailed {
				t.Fatalf("err=%v, want failed=%v", err, tc.wantFailed)
			}
			data, _ := os.ReadFile(calls)
			if got := strings.Split(strings.TrimSpace(string(data)), "\n"); !reflect.DeepEqual(got, tc.wantCalls) {
				t.Fatalf("calls=%q, want %q", got, tc.wantCalls)
			}
			if got := d.youtubeAlternateFirst.Load(); got != tc.wantAlternateFirst {
				t.Fatalf("alternate clients first=%v, want %v", got, tc.wantAlternateFirst)
			}
			downloaded, err := readManifest(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.wantFailed && len(downloaded) != len(tc.selected) {
				t.Fatalf("downloaded=%d, want %d", len(downloaded), len(tc.selected))
			}
			for _, completed := range reported {
				if completed > len(tc.selected) {
					t.Fatalf("progress=%v exceeds %d", reported, len(tc.selected))
				}
			}
			if playlist && (len(reported) == 0 || reported[len(reported)-1] != len(tc.selected)) {
				t.Fatalf("progress=%v, want it to end at %d", reported, len(tc.selected))
			}
		})
	}
}

func TestYouTubeClientArgs(t *testing.T) {
	for clients, want := range map[string][]string{
		"":             nil,
		"default":      nil,
		"tv_simply":    {"--extractor-args", "youtube:player_client=tv_simply"},
		"default,-web": {"--extractor-args", "youtube:player_client=default,-web"},
	} {
		if got := youtubeClientArgs(clients); !reflect.DeepEqual(got, want) {
			t.Errorf("youtubeClientArgs(%q)=%q, want %q", clients, got, want)
		}
	}
}

func TestMissingItems(t *testing.T) {
	manifest := filepath.Join(t.TempDir(), "manifest.jsonl")
	if got := missingItems(manifest, []int{1}, false); !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("no manifest: missing=%v", got)
	}
	if err := os.WriteFile(manifest, []byte(`{"id":"a","playlist_index":4}`+"\n"+`{"id":"b","playlist_index":9}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := missingItems(manifest, []int{1}, false); got != nil {
		t.Fatalf("single video downloaded: missing=%v", got)
	}
	if got := missingItems(manifest, []int{4, 6, 9, 11}, true); !reflect.DeepEqual(got, []int{6, 11}) {
		t.Fatalf("playlist: missing=%v", got)
	}
}

func TestYouTubeLoginChallenge(t *testing.T) {
	for message, want := range map[string]bool{
		"WARNING: preliminary notice\nERROR: [youtube] abc: Sign in to confirm you’re not a bot.": true,
		"WARNING: [youtube] abc: Sign in to confirm you’re not a bot.":                            false,
		"ERROR: [youtube] abc: Sign in to confirm your age.\nWARNING: not a bot":                  false,
		"ERROR: [youtube] abc: Private video. Use --cookies":                                      false,
		"ERROR: [other] abc: Sign in to confirm you’re not a bot.":                                false,
	} {
		if got := youtubeLoginChallenge(message); got != want {
			t.Errorf("youtubeLoginChallenge(%q) = %v, want %v", message, got, want)
		}
	}
}

func TestYouTubeSignInRequired(t *testing.T) {
	for stderr, want := range map[string]bool{
		"ERROR: [youtube] abc: Sign in to confirm you're not a bot. Use --cookies-from-browser or --cookies for the authentication.": true,
		"ERROR: [youtube] abc: This video may be inappropriate for some users.":                                                      true,
		"ERROR: [youtube] abc: Join this channel to get access to members-only content like this video.":                             true,
		"ERROR: [youtube] abc: Private video. Sign in if you've been granted access to this video":                                   true,
		"ERROR: unable to download video data: HTTP Error 403: Forbidden":                                                            false,
		"ERROR: [youtube] abc: Video unavailable":                                                                                    false,
	} {
		if got := youtubeSignInRequired(stderr); got != want {
			t.Errorf("youtubeSignInRequired(%q)=%v, want %v", stderr, got, want)
		}
	}
}
