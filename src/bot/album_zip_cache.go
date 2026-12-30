package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/telegram"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// A document can only be replayed to its original recipient in their private
// chat. Keep neither share URLs nor album contents in this bounded RAM cache.
type albumZIPKey struct {
	owner       int64
	fingerprint [sha256.Size]byte
}

type albumZIPDocument struct {
	id      string
	size    int64
	expires time.Time
}

var youtubeMusicAlbumID = regexp.MustCompile(`^OLAK5uy_[A-Za-z0-9_-]{33}$`)

func albumZIPListID(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host != u.Hostname() {
		return ""
	}
	switch strings.ToLower(u.Hostname()) {
	case "youtube.com", "www.youtube.com", "music.youtube.com", "m.youtube.com", "youtu.be":
	default:
		return ""
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query["list"]) != 1 {
		return ""
	}
	return query["list"][0]
}

// YouTube Music can label a generated album's container as unlisted even
// when all tracks are public. Never infer that exception from the URL alone.
func reusableZIPPlaylist(rawURL string, info *mediaInfo) bool {
	switch info.Availability {
	case "", "public":
		return true
	case "unlisted":
		return info.Type == "playlist" && info.Extractor == "youtube:tab" &&
			youtubeMusicAlbumID.MatchString(info.ID) && info.ID == albumZIPListID(rawURL)
	default:
		return false
	}
}

// The caller has already checked the callback owner, range and file limits.
// A fresh snapshot is required; receipts deserialized after a restart do not
// carry the transient eligibility flag. Repetitions and order are significant.
func (a *app) albumKey(ctx context.Context, p pendingURL, format, quality string) (albumZIPKey, bool) {
	if !a.cfg.AlbumZIPCache || p.UserID <= 0 || p.ChatID != p.UserID || p.Delivery != "zip" ||
		!p.Preview.IsPlaylist || len(p.Batch) != 0 || searchedTracklist(p.Preview) || len(p.confirmed) != 0 || !validDownloadOption(format, quality) {
		return albumZIPKey{}, false
	}
	start, n := max(p.RangeStart, 1), selectedTrackCount(p)
	if n <= playlistZIPThreshold || n > playlistZIPBatchSize(format, quality) || !hasPlaylistSnapshot(p.Preview, start, start+n-1) {
		return albumZIPKey{}, false
	}
	listID := albumZIPListID(p.URL)
	if listID == "" {
		return albumZIPKey{}, false
	}
	tracks := p.Preview.PlaylistSnapshot[start-1 : start-1+n]
	for i, track := range tracks {
		if !track.zipReusable || !youtubeIDPattern.MatchString(track.ID) || receiptFrom(ctx).sent(start+i) {
			return albumZIPKey{}, false
		}
	}
	// Structured encoding avoids ambiguous separators in titles and artists.
	data, err := json.Marshal([]any{listID, start, format, quality, tracks})
	return albumZIPKey{p.UserID, sha256.Sum256(data)}, err == nil
}

func (a *app) rememberAlbumZIP(key albumZIPKey, doc albumZIPDocument, p pendingURL, format, quality string, results []downloadResult) {
	if doc.id == "" || doc.size <= 0 || doc.size > a.fileLimit() || len(results) != selectedTrackCount(p) {
		return
	}
	start := max(p.RangeStart, 1)
	for i, r := range results {
		track := p.Preview.PlaylistSnapshot[start+i-1]
		if r.Position != start+i || r.CacheKey != sourceCacheKey("youtube", track.ID, format, quality) ||
			r.Quality != quality || !strings.EqualFold(filepath.Ext(r.FilePath), "."+format) {
			return
		}
	}
	ttl := 30 * time.Minute
	if a.cfg.CacheTTL > 0 {
		ttl = min(ttl, a.cfg.CacheTTL)
	}
	doc.expires = time.Now().Add(ttl)
	a.mu.Lock()
	a.albumZIPs.set(key, doc)
	a.mu.Unlock()
}

func (a *app) forgetAlbumZIPs(userID int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.albumZIPs.order = slices.DeleteFunc(a.albumZIPs.order, func(k albumZIPKey) bool {
		if k.owner != userID {
			return false
		}
		delete(a.albumZIPs.entries, k)
		return true
	})
}

// A transport failure may be an unacknowledged delivery. Only a definite
// rejection of the file ID permits a second send via the normal ZIP path.
func (a *app) tryAlbumZIP(ctx context.Context, key albumZIPKey, p pendingURL, format, lang string) (bool, error) {
	a.mu.Lock()
	doc, ok := a.albumZIPs.get(key)
	if ok && (!time.Now().Before(doc.expires) || doc.size > a.fileLimit()) {
		a.albumZIPs.delete(key)
		ok = false
	}
	a.mu.Unlock()
	if !ok {
		return false, nil
	}
	n := selectedTrackCount(p)
	document := tg.NewDocument(p.ChatID, tg.FileID(doc.id))
	document.Caption = locale.Text("zip_caption", lang, "count", strconv.Itoa(n), "size", humanSize(doc.size, lang), "fmt", strings.ToUpper(format), "skipped", "")
	document.ParseMode = "HTML"
	started := time.Now()
	msg, err := telegram.SendContext(ctx, a.bot, document)
	confirmed := err == nil && confirmedDocument(msg)
	logMediaStageContext(ctx, "zip_file_id_send", "telegram", started, 0, confirmed, "mode", "zip", "cache_hit", confirmed)
	if !confirmed {
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		if invalidCachedFileError(err) {
			a.mu.Lock()
			if current, _ := a.albumZIPs.get(key); current == doc {
				a.albumZIPs.delete(key)
			}
			a.mu.Unlock()
			return false, nil
		}
		a.sendText(p.ChatID, locale.Text("zip_delivery_unconfirmed", lang), "", nil)
		return true, errCacheDelivery
	}
	positions := make([]confirmedPosition, n)
	for i := range positions {
		positions[i] = confirmedPosition{max(1, p.RangeStart) + i, true}
	}
	a.confirmPositions(receiptFrom(ctx), positions, true)
	mediaOperationFromContext(ctx).delivered(ctx)
	a.sendText(p.ChatID, locale.Text("zip_sent", lang), "", nil)
	return true, nil
}
