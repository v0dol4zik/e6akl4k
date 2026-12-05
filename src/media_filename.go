package main

import (
	"path/filepath"
	"strings"
)

const maxDownloadFileNameRunes = 180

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
		name = artist + " - " + title
	}
	name = sanitizeArchiveName(name)
	extensionRunes := len([]rune(extension))
	return shortenRunes(name, max(1, maxDownloadFileNameRunes-extensionRunes)) + extension
}
