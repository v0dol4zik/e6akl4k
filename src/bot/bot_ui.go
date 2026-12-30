package main

import (
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"musicbot/src/internal/locale"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func languageKeyboard() *tgbotapi.InlineKeyboardMarkup {
	rows := make([][]tgbotapi.InlineKeyboardButton, 0, len(locale.Order))
	for _, code := range locale.Order {
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Languages[code], "setlang:"+code)))
	}
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData("🌐 как в Telegram / use Telegram language", "setlang:auto")))
	markup := tgbotapi.NewInlineKeyboardMarkup(rows...)
	return &markup
}

// helpSectionIDs enumerates help sections in button order; help:main returns to the table of contents.
var helpSectionIDs = []string{"search", "links", "collections", "formats"}

// helpKeyboard renders the main help screen: two section buttons per row.
func helpKeyboard(lang string) *tgbotapi.InlineKeyboardMarkup {
	rows := make([][]tgbotapi.InlineKeyboardButton, 0, len(helpSectionIDs))
	for i := 0; i < len(helpSectionIDs); i += 2 {
		end := i + 2
		if end > len(helpSectionIDs) {
			end = len(helpSectionIDs)
		}
		row := make([]tgbotapi.InlineKeyboardButton, 0, end-i)
		for _, section := range helpSectionIDs[i:end] {
			row = append(row, tgbotapi.NewInlineKeyboardButtonData(locale.Text("help_section_"+section, lang), "help:"+section))
		}
		rows = append(rows, row)
	}
	markup := tgbotapi.NewInlineKeyboardMarkup(rows...)
	return &markup
}

// helpBackKeyboard renders the single button that returns to the main help screen.
func helpBackKeyboard(lang string) *tgbotapi.InlineKeyboardMarkup {
	markup := tgbotapi.NewInlineKeyboardMarkup(tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData(locale.Text("help_section_back", lang), "help:main"),
	))
	return &markup
}

type downloadOption struct {
	labelKey, format, quality string
}

// downloadOptions lists the selectable format/quality pairs in keyboard order.
var downloadOptions = []downloadOption{
	{"btn_mp3_best", "mp3", "best"},
	{"btn_mp3_128", "mp3", "128"},
	{"btn_mp3_320", "mp3", "320"},
	{"btn_flac", "flac", "best"},
	{"btn_m4a", "m4a", "best"},
	{"btn_ogg", "ogg", "best"},
}

func formatKeyboard(key, lang string) *tgbotapi.InlineKeyboardMarkup {
	buttons := make([][2]string, 0, len(downloadOptions))
	for _, option := range downloadOptions {
		buttons = append(buttons, [2]string{locale.Text(option.labelKey, lang), "dl:" + option.format + ":" + option.quality + ":" + key})
	}
	rows := make([][]tgbotapi.InlineKeyboardButton, 0, len(buttons)+2)
	for _, button := range buttons {
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(button[0], button[1])))
	}
	rows = append(rows, exportRow(key, lang))
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_cancel", lang), "cancel:"+key)))
	markup := tgbotapi.NewInlineKeyboardMarkup(rows...)
	return &markup
}

// exportRow offers the tracklist and the cover of a shown preview without consuming it.
func exportRow(key, lang string) []tgbotapi.InlineKeyboardButton {
	return tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_export", lang), "export:"+key),
		tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_cover", lang), "cover:"+key),
	)
}

// settingsKeyboard offers the formatKeyboard options as defaults plus "ask each time".
func settingsKeyboard(lang string) *tgbotapi.InlineKeyboardMarkup {
	rows := make([][]tgbotapi.InlineKeyboardButton, 0, len(downloadOptions)+1)
	for _, option := range downloadOptions {
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text(option.labelKey, lang), "pref:"+option.format+":"+option.quality)))
	}
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("settings_ask_each_time", lang), "pref:ask")))
	markup := tgbotapi.NewInlineKeyboardMarkup(rows...)
	return &markup
}

// historyLabel renders one /history entry as "artist — title" or a fallback on the cache key.
func historyLabel(item historyItem) string {
	title := strings.TrimSpace(item.Title)
	artist := strings.TrimSpace(item.Artist)
	switch {
	case title != "" && artist != "":
		return artist + " — " + title
	case title != "":
		return title
	case artist != "":
		return artist
	default:
		return item.CacheKey
	}
}

func historyText(items []historyItem, lang string) string {
	lines := make([]string, 0, len(items)+1)
	lines = append(lines, locale.Text("history_title", lang))
	for index, item := range items {
		format := strings.ToUpper(strings.SplitN(item.Format, ":", 2)[0])
		lines = append(lines, fmt.Sprintf("%d. %s · %s", index+1, html.EscapeString(historyLabel(item)), html.EscapeString(format)))
	}
	return strings.Join(lines, "\n")
}

// historyKeyboard offers one "hist:<id>" button per entry plus a "hist:clear" button.
func historyKeyboard(items []historyItem, lang string) *tgbotapi.InlineKeyboardMarkup {
	rows := make([][]tgbotapi.InlineKeyboardButton, 0, len(items)+1)
	for index, item := range items {
		label := shortenRunes(fmt.Sprintf("%d. %s", index+1, historyLabel(item)), 40)
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(label, "hist:"+strconv.FormatInt(item.ID, 10))))
	}
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_history_clear", lang), "hist:clear")))
	markup := tgbotapi.NewInlineKeyboardMarkup(rows...)
	return &markup
}

// preferenceLabel renders a stored default; an empty format means "ask each time".
func preferenceLabel(format, quality, lang string) string {
	if format == "" {
		return locale.Text("settings_ask_each_time", lang)
	}
	for _, option := range downloadOptions {
		if option.format == format && option.quality == quality {
			return locale.Text(option.labelKey, lang)
		}
	}
	return strings.ToUpper(format) + " " + quality
}

func deliveryKeyboard(key, format, quality, lang string) *tgbotapi.InlineKeyboardMarkup {
	markup := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_zip_yes", lang), "delivery:zip:"+format+":"+quality+":"+key)),
		tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_zip_no", lang), "delivery:individual:"+format+":"+quality+":"+key)),
		tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_cancel", lang), "cancel:"+key)),
	)
	return &markup
}

func downloadCancelKeyboard(key, lang string) *tgbotapi.InlineKeyboardMarkup {
	markup := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_cancel", lang), "cancel_download:"+key)),
	)
	return &markup
}

// maxRangeButtons caps the number of custom ranges on one page.
const maxRangeButtons = 12

func rangeKeyboard(key string, count, limit int, lang string) *tgbotapi.InlineKeyboardMarkup {
	return rangePageKeyboard(key, count, limit, 1, lang, true)
}

// Page numbers and track positions are one-based. Only the keyboard changes
// when paging, so the preview (including pasted tracklists) stays intact.
func rangePageKeyboard(key string, count, limit, page int, lang string, withExport bool) *tgbotapi.InlineKeyboardMarkup {
	if count < 0 || limit < 1 {
		return nil
	}
	width := min(playlistRangeWidth(count), limit)
	span := width * maxRangeButtons
	pages := 1 + (count-1)/span
	if page < 1 || page > pages {
		return nil
	}
	var rows [][]tgbotapi.InlineKeyboardButton
	if pages == 1 && count > 0 {
		rows = rangeShortcuts(key, count, limit, lang)
	}
	first := 1 + (page-1)*span
	var row []tgbotapi.InlineKeyboardButton
	for offset := 0; offset < span && offset <= count-first; offset += width {
		start := first + offset
		end := start + min(width-1, count-start)
		// On a single page the shortcuts already include these ranges.
		if pages == 1 && start == 1 && (end == 10 || end == 25 || end == count) {
			continue
		}
		label := locale.Text("btn_range_custom", lang, "start", strconv.Itoa(start), "end", strconv.Itoa(end))
		row = append(row, tgbotapi.NewInlineKeyboardButtonData(label, "range:"+strconv.Itoa(start)+"-"+strconv.Itoa(end)+":"+key))
		if len(row) == 2 {
			rows = append(rows, row)
			row = nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	if pages > 1 {
		var navigation []tgbotapi.InlineKeyboardButton
		nav := func(name string, target int) tgbotapi.InlineKeyboardButton {
			number := strconv.Itoa(target)
			label := locale.Text(name, lang, "page", number, "pages", strconv.Itoa(pages))
			return tgbotapi.NewInlineKeyboardButtonData(label, "range:page"+number+":"+key)
		}
		if page > 1 {
			navigation = append(navigation, nav("btn_range_prev", page-1))
		}
		if page < pages {
			navigation = append(navigation, nav("btn_range_next", page+1))
		}
		rows = append(rows, navigation)
	}
	if withExport {
		rows = append(rows, exportRow(key, lang))
	}
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_cancel", lang), "cancel:"+key)))
	markup := tgbotapi.NewInlineKeyboardMarkup(rows...)
	return &markup
}

func rangeShortcuts(key string, count, limit int, lang string) [][]tgbotapi.InlineKeyboardButton {
	var rows [][]tgbotapi.InlineKeyboardButton
	effective := min(count, limit)
	if count <= limit {
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_range_all", lang), "range:all:"+key)))
	} else {
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_range_limit", lang, "limit", strconv.Itoa(limit)), "range:limit:"+key)))
	}
	if effective >= 10 {
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_range_10", lang), "range:10:"+key)))
	}
	if effective >= 25 {
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(locale.Text("btn_range_25", lang), "range:25:"+key)))
	}
	return rows
}

// playlistRangeWidth is the narrowest range width whose buttons cover count tracks without
// going over maxRangeButtons.
func playlistRangeWidth(count int) int {
	widths := []int{10, 25, 50, 100, 250, 500, 1000}
	for _, width := range widths {
		if count <= width*maxRangeButtons {
			return width
		}
	}
	return widths[len(widths)-1]
}

func validDownloadOption(format, quality string) bool {
	switch strings.ToLower(format) {
	case "mp3":
		return quality == "best" || quality == "128" || quality == "320"
	case "flac", "m4a", "ogg":
		return quality == "best"
	default:
		return false
	}
}

func telegramAudioFormat(format string) bool {
	format = strings.ToLower(format)
	return format == "mp3" || format == "m4a"
}

func searchKeyboard(keys []string, candidates []inlineCandidate, lang string) *tgbotapi.InlineKeyboardMarkup {
	rows := make([][]tgbotapi.InlineKeyboardButton, 0, len(keys))
	for i, key := range keys {
		marker := "≈"
		switch candidates[i].Match {
		case "exact":
			marker = "✅"
		case "variant":
			marker = "⚠️"
		}
		source := "YT"
		label := marker + " " + candidates[i].Title
		if candidates[i].Artist != "" {
			label = candidates[i].Artist + " — " + label
		}
		if candidates[i].Duration != "" {
			label += " · " + candidates[i].Duration
		}
		label += " · " + source
		label = shortenRunes(label, 58)
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(label, "pick:"+key)))
	}
	markup := tgbotapi.NewInlineKeyboardMarkup(rows...)
	return &markup
}

func formatETA(duration time.Duration, lang string) string {
	if duration < time.Minute {
		return locale.Text("eta_less_minute", lang)
	}
	minutes := int(duration / time.Minute)
	if minutes < 60 {
		return locale.Text("eta_minutes", lang, "count", strconv.Itoa(minutes))
	}
	return locale.Text("eta_hours_minutes", lang, "hours", strconv.Itoa(minutes/60), "minutes", strconv.Itoa(minutes%60))
}

// detectURL returns the first valid media link found in text, or an empty string.
func detectURL(text string) string {
	urls := detectURLs(text, 1)
	if len(urls) == 0 {
		return ""
	}
	return urls[0]
}

// detectURLs returns every valid media link in text in order of appearance,
// without duplicates. A max of zero or less means no cap.
func detectURLs(text string, max int) []string {
	var urls []string
	seen := make(map[string]struct{})
	for _, match := range urlPattern.FindAllStringIndex(text, -1) {
		// Do not turn a suffix of another hostname, scheme or credential into a link.
		if match[0] > 0 {
			previous, _ := utf8.DecodeLastRuneInString(text[:match[0]])
			if unicode.IsLetter(previous) || unicode.IsDigit(previous) || strings.ContainsRune("._-/@\\%", previous) {
				continue
			}
		}
		normalized := normalizeDetectedURL(text[match[0]:match[1]])
		if normalized == "" {
			continue
		}
		if _, duplicate := seen[normalized]; duplicate {
			continue
		}
		seen[normalized] = struct{}{}
		urls = append(urls, normalized)
		if max > 0 && len(urls) >= max {
			break
		}
	}
	return urls
}

// normalizeDetectedURL adds a scheme when missing and rejects links with user info or unknown hosts.
func normalizeDetectedURL(rawURL string) string {
	if !strings.HasPrefix(strings.ToLower(rawURL), "http://") && !strings.HasPrefix(strings.ToLower(rawURL), "https://") {
		rawURL = "https://" + rawURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User != nil || !allowedHost(parsed.Hostname()) {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "vkvideo.ru" || host == "m.vkvideo.ru" {
		if vkVideoID(rawURL) == "" {
			return ""
		}
		return rawURL
	}
	if vkMusicHost(host) {
		if parsed.Host != parsed.Hostname() {
			return ""
		}
		if target, ok := parseVKMusicURL(rawURL); ok {
			return target.canonicalURL()
		}
		if strings.HasPrefix(parsed.EscapedPath(), "/audio_playlist") || strings.HasPrefix(parsed.EscapedPath(), "/music/album/") || (strings.HasPrefix(parsed.EscapedPath(), "/audio") && parsed.Path != "/audio" && !strings.HasPrefix(parsed.Path, "/audios")) {
			return ""
		}
	}
	if host == "newgrounds.com" || host == "www.newgrounds.com" {
		// Accept only public audio pages; canonical links also share the URL cache.
		match := newgroundsAudioPathPattern.FindStringSubmatch(parsed.EscapedPath())
		if parsed.Port() != "" || len(match) != 2 {
			return ""
		}
		return "https://www.newgrounds.com/audio/listen/" + match[1]
	}
	if id := youtubeSampleID(parsed); id != "" {
		return "https://www.youtube.com/watch?v=" + id
	}
	return rawURL
}

// youtubeSampleID reads the video of a YouTube Samples share link (youtube.com/samples/<id>),
// which yt-dlp takes for a channel named "samples".
func youtubeSampleID(parsed *url.URL) string {
	host := strings.TrimPrefix(strings.ToLower(strings.TrimSuffix(parsed.Hostname(), ".")), "www.")
	if host != "youtube.com" && !strings.HasSuffix(host, ".youtube.com") {
		return ""
	}
	segments := strings.FieldsFunc(parsed.Path, func(r rune) bool { return r == '/' })
	if len(segments) != 2 || segments[0] != "samples" || !youtubeIDPattern.MatchString(segments[1]) {
		return ""
	}
	return segments[1]
}

func allowedHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "newgrounds.com" || host == "www.newgrounds.com" || host == "vkvideo.ru" || host == "m.vkvideo.ru" {
		return true
	}
	for _, domain := range []string{"youtube.com", "youtu.be", "spotify.com", "soundcloud.com", "music.apple.com", "deezer.com", "tidal.com", "bandcamp.com", "vk.com", "vk.ru", "ok.ru", "mixcloud.com", "audiomack.com"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	parts := strings.Split(host, ".")
	if len(parts) != 3 || parts[0] != "music" || parts[1] != "yandex" {
		return false
	}
	for _, tld := range []string{"ru", "by", "kz", "uz", "com"} {
		if parts[2] == tld {
			return true
		}
	}
	return false
}

func humanSize(size int64, lang string) string {
	units := locale.SizeUnits[lang]
	if len(units) == 0 {
		units = locale.SizeUnits[locale.Default]
	}
	value := float64(size)
	for _, unit := range units[:len(units)-1] {
		if value < 1024 {
			return fmt.Sprintf("%.1f %s", value, unit)
		}
		value /= 1024
	}
	return fmt.Sprintf("%.1f %s", value, units[len(units)-1])
}

// sourceDisplayName maps a URL or bare host to the display name of the download source.
// Unknown or missing hosts return "", which callers render without the source part.
func sourceDisplayName(raw string) string {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" || raw == "unknown" {
		return ""
	}
	host := raw
	if strings.Contains(raw, "/") {
		parse := raw
		if !strings.Contains(raw, "://") {
			parse = "https://" + raw
		}
		if parsed, err := url.Parse(parse); err == nil && parsed.Hostname() != "" {
			host = parsed.Hostname()
		}
	}
	switch {
	case host == "music.youtube.com":
		return "YouTube Music"
	case host == "youtu.be" || strings.HasSuffix(host, "youtube.com"):
		return "YouTube"
	case host == "soundcloud.com" || strings.HasSuffix(host, ".soundcloud.com"):
		return "SoundCloud"
	case host == "bandcamp.com" || strings.HasSuffix(host, ".bandcamp.com"):
		return "Bandcamp"
	case host == "newgrounds.com" || strings.HasSuffix(host, ".newgrounds.com"):
		return "Newgrounds"
	case host == "vkvideo.ru" || host == "m.vkvideo.ru" || host == "vk.ru" || host == "vk.com" || strings.HasSuffix(host, ".vk.ru") || strings.HasSuffix(host, ".vk.com"):
		return "VK"
	case host == "mixcloud.com" || strings.HasSuffix(host, ".mixcloud.com"):
		return "Mixcloud"
	case host == "audiomack.com" || strings.HasSuffix(host, ".audiomack.com"):
		return "Audiomack"
	case host == "music.yandex.ru" || host == "music.yandex.com" || host == "yandex.ru" || strings.HasSuffix(host, ".yandex.ru") || strings.HasSuffix(host, ".yandex.com"):
		return "Яндекс Музыка"
	case host == "spotify.com" || strings.HasSuffix(host, ".spotify.com"):
		return "Spotify"
	case host == "deezer.com" || strings.HasSuffix(host, ".deezer.com"):
		return "Deezer"
	case host == "last.fm" || strings.HasSuffix(host, ".last.fm"):
		return "last.fm"
	case host == "sber.ru" || host == "zvuk.com" || strings.HasSuffix(host, ".zvuk.com"):
		return "Звук"
	default:
		return ""
	}
}

// buildCaption renders the caption under a sent track: bold title, artist, duration
// and one plain information line with the format, quality, source and size.
func buildCaption(result downloadResult, size int64, format, lang string, index, total int) string {
	if result.Position > 0 && result.Total > 0 {
		index, total = result.Position, result.Total
	}
	title := shortenRunes(firstNonEmpty(displayTrackTitle(result.Artist, result.Title), strings.TrimSuffix(filepath.Base(result.FilePath), filepath.Ext(result.FilePath))), maxTitleLength)
	lines := []string{"<b>" + html.EscapeString(title) + "</b>"}
	if result.Artist != "" {
		lines = append(lines, html.EscapeString(shortenRunes(result.Artist, maxTitleLength)))
	}
	if result.Duration != "" {
		lines = append(lines, html.EscapeString(result.Duration))
	}
	var details []string
	if format != "" {
		detail := strings.ToUpper(format)
		if result.Quality != "" && strings.ToUpper(result.Quality) != strings.ToUpper(format) {
			detail += " " + strings.ToUpper(result.Quality)
		}
		details = append(details, detail)
	}
	if source := firstNonEmpty(sourceDisplayName(result.Source), sourceDisplayName(result.URL)); source != "" {
		details = append(details, source)
	}
	if size > 0 {
		details = append(details, humanSize(size, lang))
	}
	if len(details) > 0 {
		lines = append(lines, strings.Join(details, " · "))
	}
	if total > 1 {
		lines = append(lines, fmt.Sprintf("[%d/%d]", index, total))
	}
	return strings.Join(lines, "\n")
}

func shortenRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	if limit <= 1 {
		return string(runes[:limit])
	}
	return string(runes[:limit-1]) + "…"
}

func regularFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func allFailed(results []downloadResult) bool {
	for _, result := range results {
		if result.Error == "" {
			return false
		}
	}
	return true
}
