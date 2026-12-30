package main

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"musicbot/src/internal/locale"
)

var vkVideoPath = regexp.MustCompile(`^/(clip|video)(-?[1-9][0-9]{0,18})_([1-9][0-9]{0,18})/?$`)

// Only direct, unambiguous video IDs may use the VK account. In particular,
// never feed wall links, embedded players, access keys or redirects to it.
func vkVideoID(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host != u.Hostname() || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	switch strings.ToLower(u.Host) {
	case "vk.com", "www.vk.com", "m.vk.com", "vk.ru", "www.vk.ru", "m.vk.ru", "vkvideo.ru", "m.vkvideo.ru":
	default:
		return ""
	}
	m := vkVideoPath.FindStringSubmatch(u.EscapedPath())
	if m == nil {
		return ""
	}
	for _, n := range m[2:] {
		if _, err := strconv.ParseInt(n, 10, 64); err != nil {
			return ""
		}
	}
	return m[2] + "_" + m[3]
}

func vkVideoArgsID(args []string) string {
	if n := len(args); n >= 2 && args[n-2] == "--" {
		return vkVideoID(args[n-1])
	}
	return ""
}

// Inline queries have a short deadline. Do not start a slow session while
// the user is still typing; a chosen article gets a fresh, full preview.
type vkVideoGuestOnlyKey struct{}

// Preview and download take the same route. A guest success never needs a
// session. An explicit sign-in prompt gets one retry, using only the video ID.
func (d *downloader) runVKVideo(ctx context.Context, args []string, id string, run func([]string) ([]byte, string, error)) ([]byte, string, error) {
	out, message, err := run(args)
	if !errors.Is(err, vkVideoLogin) || ctx.Value(vkVideoGuestOnlyKey{}) != nil {
		return out, message, err
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	release, err := d.vkGate.acquire(ctx)
	if err != nil {
		return nil, "", err
	}
	defer release()
	cookies, cleanCookies, err := d.vkSessionCookies()
	if err != nil {
		if errors.Is(err, errVKMusicSessionRequired) {
			return nil, vkVideoSession.Error(), vkVideoSession
		}
		return nil, "", err
	}
	defer cleanCookies()
	retry := append([]string(nil), args...)
	retry[len(retry)-1] = "https://vk.ru/video" + id
	retry, cleanPlugin, err := d.vkSessionExtractorArgs(retry, false)
	if err != nil {
		return nil, "", err
	}
	defer cleanPlugin()
	return run(argsBeforeSeparator(retry, "--cookies", cookies, "--use-extractors", "vk_video", "--abort-on-unavailable-fragments"))
}

type vkVideoError string

const (
	vkVideoLogin       vkVideoError = "vk_video_login"
	vkVideoSession     vkVideoError = "vk_video_session"
	vkVideoPrivate     vkVideoError = "vk_video_private"
	vkVideoDeleted     vkVideoError = "vk_video_deleted"
	vkVideoUnavailable vkVideoError = "vk_video_unavailable"
	vkVideoFailed      vkVideoError = "vk_video_failed"
)

func (e vkVideoError) Error() string { return locale.Text(string(e), locale.Default) }

// downloadResult stores messages, not errors. Translate only known, sanitized
// messages and leave errors from other sources unchanged.
func localizedMediaError(message, lang string) string {
	if message == errYouTubeStalled.Error() {
		return locale.Text("export_timeout", lang)
	}
	if code := vkVideoErrorCode(message); code != "" {
		return locale.Text(string(code), lang)
	}
	return message
}

func vkVideoErrorCode(message string) vkVideoError {
	for _, code := range []vkVideoError{vkVideoLogin, vkVideoSession, vkVideoPrivate, vkVideoDeleted, vkVideoUnavailable, vkVideoFailed} {
		if message == code.Error() {
			return code
		}
	}
	return ""
}

// VK can send English text directly (code 8), or yt-dlp can synthesize
// its standard login request (code 3). Do not treat 403 as a login request.
var vkVideoLoginPrompt = regexp.MustCompile(`(?m)^error: \[vk\] (?:-?[0-9]+_[0-9]+: )?(?:this )?video(?: -?[0-9]+_[0-9]+)?(?: is)? only available (?:to signed-in|for registered) users\b`)

// Never pass subprocess output containing signed URLs, cookie rows or proxy
// credentials to the log, the database or Telegram. Only VK's explicit guest
// login error warrants a retry; private, deleted, network and 403 errors do not.
func vkVideoProcessError(stderr string, err error) (string, error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "", err
	}
	low := strings.ToLower(stderr)
	if err == nil && !strings.Contains(low, "error:") {
		return "", nil
	}
	code := vkVideoFailed
	switch {
	case strings.Contains(low, "vk_video:private"), strings.Contains(low, "private video"), strings.Contains(low, "video is private"), strings.Contains(low, "access denied"), strings.Contains(low, "приватн"):
		code = vkVideoPrivate
	case strings.Contains(low, "vk_video:deleted"), strings.Contains(low, "deleted"), strings.Contains(low, "removed"), strings.Contains(low, "does not exist"), strings.Contains(low, "удален"), strings.Contains(low, "удалён"):
		code = vkVideoDeleted
	case strings.Contains(low, "vk_video:session"), strings.Contains(low, "vk_video:challenge"):
		code = vkVideoSession
	case strings.Contains(low, "vk_video:unavailable"), strings.Contains(low, "not available in your region"):
		code = vkVideoUnavailable
	case vkVideoLoginPrompt.MatchString(low):
		code = vkVideoLogin
	}
	return code.Error(), code
}
