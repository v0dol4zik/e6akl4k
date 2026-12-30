package main

import (
	"path/filepath"
	"strings"
)

const maxDownloadFileNameRunes = 180

// Only remove an explicit artist prefix in presentation. Keep provider metadata
// unchanged for search ranking, fingerprints, history and user-supplied tags.
func displayTrackTitle(artist, title string) string {
	if prefix, rest, ok := splitArtistTitle(title); ok && strings.EqualFold(prefix, strings.TrimSpace(artist)) {
		return rest
	}
	return title
}

// downloadFileName is the user-facing multipart filename. Internal yt-dlp paths keep their
// numeric IDs for cache and session handling; Telegram and ZIP entries get metadata instead.
func downloadFileName(result downloadResult) string {
	extension := sanitizeArchiveName(filepath.Ext(result.FilePath))
	title := strings.TrimSpace(result.Title)
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(result.FilePath), filepath.Ext(result.FilePath))
	}
	name := title
	if artist := strings.TrimSpace(result.Artist); artist != "" {
		name = artist + " - " + displayTrackTitle(artist, title)
	}
	name = sanitizeArchiveName(name)
	extensionRunes := len([]rune(extension))
	return shortenRunes(name, max(1, maxDownloadFileNameRunes-extensionRunes)) + extension
}
