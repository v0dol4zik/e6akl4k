package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (a *app) useLocalZIP(item pendingURL) bool {
	return item.Delivery == "zip" && a.cfg.LocalZIPCache && a.cfg.TelegramAPIURL != "" && a.cfg.TelegramFileDir != ""
}

// Only exact single-video identities qualify. Never use fuzzy matches, local
// tag edits, or file_id entries belonging to a different encoding. A miss
// falls through to the normal download in the same admitted worker slot.
func (a *app) localZIPMember(ctx context.Context, item pendingURL, format, quality string) (downloadResult, bool, error) {
	if a.bot == nil || a.store == nil || !validDownloadOption(format, quality) {
		return downloadResult{}, false, nil
	}
	id := singleYouTubeID(item.URL)
	if id == "" || item.Preview.IsPlaylist || item.Preview.SourceID != id || !strings.EqualFold(item.Preview.Extractor, "youtube") {
		return downloadResult{}, false, nil
	}
	key := sourceCacheKey("youtube", id, format, quality)
	entry, ok := a.store.cachedAudio(ctx, key, a.cfg.CacheTTL)
	if !ok || entry.FileID == "" || entry.Format != format || entry.Quality != quality || entry.Size <= 0 || entry.Size > a.fileLimit() {
		return downloadResult{}, false, nil
	}
	session, err := randomID()
	if err != nil {
		return downloadResult{}, false, nil
	}
	dir := filepath.Join(a.downloader.downloadDir, session)
	if err = os.Mkdir(dir, 0700); err != nil {
		if diskSpaceError(err) {
			return downloadResult{}, false, errDiskFull
		}
		return downloadResult{}, false, nil
	}
	// The local Bot API may itself have to materialize the file on getFile.
	// Allow for that copy as well as our own. Never pass its path to createZIP,
	// which consumes inputs, or expose token-bearing paths in errors.
	work, finish, err := monitorDiskWrite(withDiskBudget(ctx, a.disk), dir, 2*entry.Size+(1<<20))
	if err != nil {
		a.downloader.clearSession(session)
		return downloadResult{}, false, err
	}
	path := filepath.Join(dir, "track."+format)
	metaCtx, cancel := context.WithTimeout(work, 2*time.Second)
	file, metaErr := a.telegramFile(metaCtx, entry.FileID)
	cancel()
	valid := metaErr == nil && file.FileID == entry.FileID && int64(file.FileSize) == entry.Size && filepath.IsAbs(file.FilePath)
	if valid {
		err = a.copyLocalTelegramFile(work, file.FilePath, path, entry.Size)
		info, statErr := os.Stat(path)
		valid = err == nil && statErr == nil && info.Size() == entry.Size
	}
	lease := diskScopeFrom(work).lease
	stop := firstError(checkpointDiskWrite(work), finish())
	stop = firstError(stop, ctx.Err())
	if !valid || stop != nil {
		a.downloader.clearSession(session)
		lease.reconcile()
		return downloadResult{}, false, stop
	}
	return downloadResult{
		FilePath: path, Session: session, disk: lease, URL: item.URL,
		Title: entry.Title, Artist: entry.Artist, Duration: entry.Duration,
		DurationSeconds: inlineDurationSeconds(entry.Duration), Quality: quality, Size: entry.Size, CacheKey: key,
	}, true, nil
}
