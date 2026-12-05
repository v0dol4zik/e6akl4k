package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var errYandexMusicSessionRequired = errors.New("для Яндекс Музыки нужна действующая сессия Яндекса. Администратору нужно подключить cookies Яндекс Музыки")

//go:embed yandex_music_v2.py
var yandexMusicExtractor []byte

// yandexMusicArgsTarget reports whether the target of a yt-dlp command is a Yandex Music page.
func yandexMusicArgsTarget(args []string) bool {
	for i, arg := range args {
		if arg != "--" || i+1 >= len(args) {
			continue
		}
		return yandexMusicHost(sourceHost(args[i+1]))
	}
	return false
}

// yandexMusicLink reports whether the URL points at the Yandex Music site or API.
func yandexMusicLink(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return yandexMusicHost(parsed.Hostname())
}

var yandexSingleTrackPath = regexp.MustCompile(`^/(?:album/[0-9]+/)?track/([0-9]+)$`)

func yandexSingleTrackID(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil ||
		!strings.HasPrefix(strings.ToLower(u.Hostname()), "music.yandex.") || !yandexMusicHost(u.Hostname()) {
		return ""
	}
	if m := yandexSingleTrackPath.FindStringSubmatch(u.EscapedPath()); len(m) == 2 {
		return m[1]
	}
	return ""
}

// yandexMusicCookieDomain keeps only cookies that can participate in a Yandex Music session.
func yandexMusicCookieDomain(domain string) bool {
	return hostWithin(domain, "yandex.ru") || hostWithin(domain, "yandex.net") || hostWithin(domain, "yandex.com")
}

// yandexMusicCookies returns a temporary snapshot of the Yandex session file, or an explicit error
// explaining that the administrator must provide it.
func (d *downloader) yandexMusicCookies() (string, func(), error) {
	path := d.yandexCookiesFile
	if path == "" {
		path = filepath.Join(filepath.Dir(d.downloadDir), "yandex-cookies.txt")
	}
	snapshot, err := readCookieSnapshotFile(path)
	if err != nil {
		return "", func() {}, errYandexMusicSessionRequired
	}

	var filtered bytes.Buffer
	filtered.WriteString("# Netscape HTTP Cookie File\n")
	cookies := 0
	sessionID := false
	for _, row := range bytes.Split(snapshot.data, []byte("\n")) {
		line := strings.TrimSuffix(string(row), "\r")
		if strings.TrimSpace(line) == "" || (strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "#HttpOnly_")) {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 7 {
			return "", func() {}, errYandexMusicSessionRequired
		}
		domain := strings.TrimPrefix(strings.TrimPrefix(fields[0], "#HttpOnly_"), ".")
		if !yandexMusicCookieDomain(domain) {
			continue
		}
		if (fields[1] != "TRUE" && fields[1] != "FALSE") || !strings.HasPrefix(fields[2], "/") ||
			(fields[3] != "TRUE" && fields[3] != "FALSE") || fields[5] == "" || fields[6] == "" {
			return "", func() {}, errYandexMusicSessionRequired
		}
		if _, err := strconv.ParseInt(fields[4], 10, 64); err != nil {
			return "", func() {}, errYandexMusicSessionRequired
		}
		if strings.EqualFold(fields[5], "Session_id") {
			sessionID = true
		}
		filtered.WriteString(line)
		filtered.WriteByte('\n')
		cookies++
	}
	if cookies == 0 || !sessionID {
		return "", func() {}, errYandexMusicSessionRequired
	}

	data := filtered.Bytes()
	digest := sha256.Sum256(data)
	snapshot.data = data
	snapshot.fingerprint = hex.EncodeToString(digest[:])
	return d.isolateCookieSnapshot(snapshot)
}

// yandexMusicExtractorArgs writes the modern extractor from the image and routes requests through
// the configured Yandex proxy, if any.
func (d *downloader) yandexMusicExtractorArgs(args []string) ([]string, func(), error) {
	if !yandexMusicArgsTarget(args) {
		return args, func() {}, nil
	}

	dir, err := os.MkdirTemp(d.downloadDir, ".yandex-music-extractor-*")
	if err != nil {
		return nil, func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "e6akl4k", "yt_dlp_plugins", "extractor")
	if err := os.MkdirAll(path, 0o700); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	if err := os.WriteFile(filepath.Join(path, "yandex_music_v2.py"), yandexMusicExtractor, 0o600); err != nil {
		cleanup()
		return nil, func() {}, err
	}

	options := []string{"--plugin-dirs", dir}
	options = append(options, "--socket-timeout", "30", "--retries", "5", "--extractor-retries", "5")
	for i, arg := range args {
		if arg == "--" && i+1 < len(args) {
			if proxy := d.yandexProxyFor(args[i+1]); proxy != nil {
				options = append(options, "--proxy", proxy.String())
			}
			break
		}
	}
	return argsBeforeSeparator(args, options...), cleanup, nil
}

// verifyYandexMusicAudio rejects the short smart-preview stream that Yandex serves without a
// valid session before it can enter Telegram or the persistent cache.
func (d *downloader) verifyYandexMusicAudio(ctx context.Context, path string, expected int) error {
	if expected <= 0 {
		return errors.New("Яндекс Музыка не вернула длительность трека")
	}
	seconds, err := d.audioFileDuration(ctx, path)
	if err != nil {
		return errors.New("не удалось проверить длительность трека Яндекс Музыки")
	}
	margin := max(2.0, float64(expected)*0.02)
	if seconds+margin < float64(expected) {
		return errors.New("Яндекс Музыка отдала только фрагмент трека. Администратору нужно подключить действующую сессию Яндекс Музыки")
	}
	return nil
}

func (d *downloader) yandexProxyFor(rawURL string) *url.URL {
	if d.yandexSingleProxy != nil && yandexSingleTrackID(rawURL) != "" {
		return d.yandexSingleProxy
	}
	return d.yandexProxy
}
