package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"musicbot/src/internal/locale"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	_ "modernc.org/sqlite"
)

type cachedAudio struct {
	staged    bool // transient: uploaded by this flight, not a pre-existing hit
	Key       string
	FileID    string
	Title     string
	Artist    string
	Duration  string
	Format    string
	Quality   string
	Size      int64
	MediaType string
	// Source keeps the host the audio was originally downloaded from, so cached
	// deliveries can caption it even when the track's URL is no longer around.
	Source    string
	UpdatedAt time.Time
}

// historyItem is one delivered download shown by /history.
type historyItem struct {
	ID        int64
	CacheKey  string
	Title     string
	Artist    string
	Format    string
	CreatedAt time.Time
}

type statsSnapshot struct {
	counters         map[string]int64
	DeliveredTracks  int64
	CachedDeliveries int64
	StartedAt        time.Time
	DownloadsOK      int64
	DownloadsPartial int64
	DownloadsFailed  int64
	CacheHits        int64
	Searches         int64
	RateLimited      int64
	QueueRejected    int64
	CookieErrors     int64
	Cancelled        int64
	TooLarge         int64
	UniqueUsers      int64
	CachedTracks     int64
}

type store struct {
	normalReadFailed, priorityReadFailed atomic.Bool
	db                                   *sql.DB
}

type adminRecord struct {
	UserID    int64
	AddedBy   int64
	CreatedAt time.Time
}

type auditRecord struct {
	ActorID   int64
	Action    string
	TargetID  int64
	Details   string
	CreatedAt time.Time
}

type userInfo struct {
	UserID       int64
	Language     string
	UpdatedAt    time.Time
	Downloads    int64
	LastDownload time.Time
}

func openStore(path string) (*store, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absolute), 0o700); err != nil {
		return nil, fmt.Errorf("создать каталог базы: %w", err)
	}
	uri := url.URL{Scheme: "file", Path: absolute}
	db, err := sql.Open("sqlite", uri.String()+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := os.Chmod(absolute, 0600); err != nil {
		db.Close()
		return nil, err
	}
	_ = os.Chmod(absolute+"-wal", 0o600)
	_ = os.Chmod(absolute+"-shm", 0o600)
	return s, nil
}

func (s *store) addAdmin(ctx context.Context, userID, actorID int64) (bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO admins(user_id,added_by,created_at) VALUES(?,?,unixepoch())`, userID, actorID)
	if err != nil {
		return false, err
	}
	changed, _ := result.RowsAffected()
	return changed > 0, nil
}

func (s *store) deleteAdmin(ctx context.Context, userID int64) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM admins WHERE user_id=?`, userID)
	if err != nil {
		return false, err
	}
	changed, _ := result.RowsAffected()
	return changed > 0, nil
}

func (s *store) isDynamicAdmin(ctx context.Context, userID int64) bool {
	var exists int
	return s.db.QueryRowContext(ctx, `SELECT 1 FROM admins WHERE user_id=?`, userID).Scan(&exists) == nil
}

func (s *store) admins(ctx context.Context) ([]adminRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id,added_by,created_at FROM admins ORDER BY created_at,user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []adminRecord
	for rows.Next() {
		var item adminRecord
		var created int64
		if err := rows.Scan(&item.UserID, &item.AddedBy, &created); err != nil {
			return nil, err
		}
		item.CreatedAt = time.Unix(created, 0)
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *store) audit(ctx context.Context, actorID int64, action string, targetID int64, details string) {
	if len(details) > 1000 {
		details = details[:1000]
	}
	_, _ = s.db.ExecContext(ctx, `INSERT INTO admin_audit(actor_id,action,target_id,details,created_at) VALUES(?,?,?,?,unixepoch())`, actorID, action, targetID, details)
}

func (s *store) auditLog(ctx context.Context, limit int) ([]auditRecord, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `SELECT actor_id,action,target_id,details,created_at FROM admin_audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []auditRecord
	for rows.Next() {
		var item auditRecord
		var created int64
		if err := rows.Scan(&item.ActorID, &item.Action, &item.TargetID, &item.Details, &created); err != nil {
			return nil, err
		}
		item.CreatedAt = time.Unix(created, 0)
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *store) userInfo(ctx context.Context, userID int64) (userInfo, bool, error) {
	item := userInfo{UserID: userID}
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT language,updated_at FROM users WHERE user_id=?`, userID).Scan(&item.Language, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return item, false, nil
	}
	if err != nil {
		return item, false, err
	}
	item.UpdatedAt = time.Unix(updated, 0)
	var last int64
	if err := s.db.QueryRowContext(ctx, `SELECT count(*),COALESCE(max(created_at),0) FROM download_history WHERE user_id=?`, userID).Scan(&item.Downloads, &last); err != nil {
		return item, true, err
	}
	if last > 0 {
		item.LastDownload = time.Unix(last, 0)
	}
	return item, true, nil
}

func (s *store) recordDownload(ctx context.Context, userID int64, source, format, status string, elapsed time.Duration, message, cacheKey, title, artist string) {
	if len(message) > 500 {
		message = message[:500]
	}
	_, _ = s.db.ExecContext(ctx, `INSERT INTO download_history(user_id,source,format,status,elapsed_ms,error,cache_key,title,artist,created_at) VALUES(?,?,?,?,?,?,?,?,?,unixepoch())`, userID, source, format, status, elapsed.Milliseconds(), message, cacheKey, title, artist)
}

// recentDownloads returns the newest delivered downloads of a user with a cache key,
// one row per cache key, newest first.
func (s *store) recentDownloads(ctx context.Context, userID int64, limit int) ([]historyItem, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,cache_key,title,artist,format,created_at FROM download_history
WHERE id IN (SELECT max(id) FROM download_history WHERE user_id=? AND status='delivered' AND cache_key<>'' GROUP BY cache_key)
ORDER BY id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []historyItem
	for rows.Next() {
		var item historyItem
		var created int64
		if err := rows.Scan(&item.ID, &item.CacheKey, &item.Title, &item.Artist, &item.Format, &created); err != nil {
			return nil, err
		}
		item.CreatedAt = time.Unix(created, 0)
		items = append(items, item)
	}
	return items, rows.Err()
}

// historyEntry returns one history row; ok is false when it does not belong to the user.
func (s *store) historyEntry(ctx context.Context, userID, id int64) (historyItem, bool) {
	var item historyItem
	var created int64
	err := s.db.QueryRowContext(ctx, `SELECT id,cache_key,title,artist,format,created_at FROM download_history WHERE id=? AND user_id=?`, id, userID).
		Scan(&item.ID, &item.CacheKey, &item.Title, &item.Artist, &item.Format, &created)
	if err != nil {
		return historyItem{}, false
	}
	item.CreatedAt = time.Unix(created, 0)
	return item, true
}

// clearHistory hides the user's /history entries. Only rows that /history can show are removed;
// failed or legacy rows stay so administrator reports keep their download counts.
func (s *store) clearHistory(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM download_history WHERE user_id=? AND status='delivered' AND cache_key<>''`, userID)
	return err
}

func (s *store) Close() error { return s.db.Close() }

func (s *store) language(ctx context.Context, userID int64) (string, bool) {
	pref, ok := s.languagePreference(ctx, userID)
	return pref.lang, ok
}

func (s *store) languagePreference(ctx context.Context, userID int64) (languagePreference, bool) {
	var p languagePreference
	err := s.db.QueryRowContext(ctx, `SELECT language,language_auto FROM users WHERE user_id=?`, userID).Scan(&p.lang, &p.automatic)
	p.persisted = err == nil
	return p, p.persisted
}

func (s *store) setLanguage(ctx context.Context, userID int64, lang string) error {
	return s.saveLanguage(ctx, userID, lang, false)
}

func (s *store) saveLanguage(ctx context.Context, userID int64, lang string, auto bool) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO users(user_id, language, language_auto, updated_at) VALUES(?,?,?,unixepoch())
ON CONFLICT(user_id) DO UPDATE SET language=excluded.language, language_auto=excluded.language_auto, updated_at=excluded.updated_at`, userID, lang, auto)
	return err
}

// userPreference returns the stored default download format and quality.
// An empty format means the user is asked every time.
func (s *store) userPreference(ctx context.Context, userID int64) (string, string, bool) {
	var format, quality string
	err := s.db.QueryRowContext(ctx, `SELECT default_format, default_quality FROM users WHERE user_id=?`, userID).Scan(&format, &quality)
	if err != nil || format == "" {
		return "", "", false
	}
	return format, quality, true
}

func (s *store) setUserPreference(ctx context.Context, userID int64, format, quality string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO users(user_id, language, default_format, default_quality, updated_at) VALUES(?,?,?,?,unixepoch())
ON CONFLICT(user_id) DO UPDATE SET default_format=excluded.default_format, default_quality=excluded.default_quality, updated_at=excluded.updated_at`, userID, locale.Default, format, quality)
	return err
}

// lastfmUser returns the linked last.fm profile, or an empty string when none is linked.
func (s *store) lastfmUser(ctx context.Context, userID int64) string {
	var name string
	_ = s.db.QueryRowContext(ctx, `SELECT lastfm_user FROM users WHERE user_id=?`, userID).Scan(&name)
	return name
}

// setLastfmUser links a last.fm profile; an empty name unlinks it.
func (s *store) setLastfmUser(ctx context.Context, userID int64, name string) error {
	if name == "" {
		_, err := s.db.ExecContext(ctx, `UPDATE users SET lastfm_user='', updated_at=unixepoch() WHERE user_id=? AND lastfm_user<>''`, userID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO users(user_id, language, lastfm_user, updated_at) VALUES(?,?,?,unixepoch())
ON CONFLICT(user_id) DO UPDATE SET lastfm_user=excluded.lastfm_user, updated_at=excluded.updated_at`, userID, locale.Default, name)
	return err
}

// notificationsOff reports whether a user muted the notices sent by /msgall and /msg.
func (s *store) notificationsOff(ctx context.Context, userID int64) bool {
	var off int
	_ = s.db.QueryRowContext(ctx, `SELECT notifications_off FROM users WHERE user_id=?`, userID).Scan(&off)
	return off != 0
}

// broadcastAllowed requires an existing recipient and a successful read.
func (s *store) broadcastAllowed(ctx context.Context, userID int64) (bool, error) {
	var off int
	err := s.db.QueryRowContext(ctx, `SELECT notifications_off FROM users WHERE user_id=?`, userID).Scan(&off)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && off == 0, err
}

func (s *store) setNotificationsOff(ctx context.Context, userID int64, off bool) error {
	value := 0
	if off {
		value = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO users(user_id, language, notifications_off, updated_at) VALUES(?,?,?,unixepoch())
ON CONFLICT(user_id) DO UPDATE SET notifications_off=excluded.notifications_off, updated_at=excluded.updated_at`, userID, locale.Default, value)
	return err
}

type noticeRecipient struct {
	UserID int64
	Lang   string
}

// noticeRecipients lists the users a broadcast reaches: everyone who chose a language, except
// the sender and those who muted notices. muted counts the latter.
func (s *store) noticeRecipients(ctx context.Context, senderID int64) (recipients []noticeRecipient, muted int, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id, language, notifications_off FROM users
WHERE user_id>0 AND user_id<>? ORDER BY user_id`, senderID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var recipient noticeRecipient
		var off int
		if err := rows.Scan(&recipient.UserID, &recipient.Lang, &off); err != nil {
			return nil, 0, err
		}
		if off != 0 {
			muted++
			continue
		}
		recipients = append(recipients, recipient)
	}
	return recipients, muted, rows.Err()
}

const telegramUsernameTTL = 30 * 24 * time.Hour

func normalizeTelegramUsername(value string) (string, bool) {
	value = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(value), "@"))
	if len(value) < 5 || len(value) > 32 {
		return "", false
	}
	for _, char := range value {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') && char != '_' {
			return "", false
		}
	}
	return strings.ToLower(value), true
}

func (s *store) observeTelegramUser(ctx context.Context, user *tgbotapi.User) error {
	if s == nil || user == nil || user.ID <= 0 {
		return nil
	}
	username, valid := normalizeTelegramUsername(user.UserName)
	if !valid {
		username = ""
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if username != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE telegram_users SET username='' WHERE username=? AND user_id<>?`, username, user.ID); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO telegram_users(user_id,username,updated_at) VALUES(?,?,unixepoch())
ON CONFLICT(user_id) DO UPDATE SET username=excluded.username, updated_at=excluded.updated_at`, user.ID, username); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) telegramUserIDByUsername(ctx context.Context, username string) (int64, bool, error) {
	username, valid := normalizeTelegramUsername(username)
	if !valid {
		return 0, false, nil
	}
	var userID int64
	err := s.db.QueryRowContext(ctx, `SELECT user_id FROM telegram_users WHERE username=? AND updated_at > ? ORDER BY updated_at DESC LIMIT 1`,
		username, time.Now().Add(-telegramUsernameTTL).Unix()).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return userID, err == nil, err
}

// telegramUsername returns the last observed username for a user, or "" when none is known.
func (s *store) telegramUsername(ctx context.Context, userID int64) string {
	var username string
	if err := s.db.QueryRowContext(ctx, `SELECT username FROM telegram_users WHERE user_id=? AND updated_at > ?`,
		userID, time.Now().Add(-telegramUsernameTTL).Unix()).Scan(&username); err != nil {
		return ""
	}
	return username
}

func (s *store) claimUserNotice(ctx context.Context, userID int64, notice string, interval time.Duration) (bool, error) {
	if s == nil || userID <= 0 || strings.TrimSpace(notice) == "" {
		return false, nil
	}
	seconds := max(int64(interval/time.Second), 0)
	result, err := s.db.ExecContext(ctx, `INSERT INTO user_notices(user_id,notice,dismissed,last_shown_at) VALUES(?,?,0,unixepoch())
ON CONFLICT(user_id,notice) DO UPDATE SET last_shown_at=unixepoch()
WHERE user_notices.dismissed=0 AND user_notices.last_shown_at <= unixepoch()-?`, userID, notice, seconds)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows > 0, err
}

func (s *store) dismissUserNotice(ctx context.Context, userID int64, notice string) error {
	if s == nil || userID <= 0 || strings.TrimSpace(notice) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO user_notices(user_id,notice,dismissed,last_shown_at) VALUES(?,?,1,0)
ON CONFLICT(user_id,notice) DO UPDATE SET dismissed=1`, userID, notice)
	return err
}

const mp3BitrateCacheSuffix = ":bitrate-v1"

// Version only explicit MP3 in SQLite; history and callers keep their logical keys.
func audioStorageKey(key string) string {
	if strings.HasSuffix(key, ":mp3:128") || strings.HasSuffix(key, ":mp3:320") {
		return key + mp3BitrateCacheSuffix
	}
	return key
}

func (s *store) cachedAudio(ctx context.Context, key string, ttl time.Duration) (cachedAudio, bool) {
	entry := cachedAudio{Key: key}
	storageKey := audioStorageKey(key)
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT file_id,title,artist,duration,format,quality,size,media_type,source,updated_at
FROM audio_cache WHERE cache_key=?`, storageKey).Scan(&entry.FileID, &entry.Title, &entry.Artist, &entry.Duration, &entry.Format, &entry.Quality, &entry.Size, &entry.MediaType, &entry.Source, &updated)
	if err != nil {
		return cachedAudio{}, false
	}
	entry.UpdatedAt = time.Unix(updated, 0)
	if ttl > 0 && time.Since(entry.UpdatedAt) > ttl {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM audio_cache WHERE cache_key=?`, storageKey)
		return cachedAudio{}, false
	}
	return entry, true
}

func (s *store) putCachedAudio(ctx context.Context, entry cachedAudio) error {
	if entry.Key == "" || entry.FileID == "" {
		return errors.New("пустой cache key или file_id")
	}
	mediaType := entry.MediaType
	if mediaType == "" {
		mediaType = "audio"
	}
	storageKey := audioStorageKey(entry.Key)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO audio_cache(cache_key,file_id,title,artist,duration,format,quality,size,media_type,source,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,unixepoch()) ON CONFLICT(cache_key) DO UPDATE SET file_id=excluded.file_id,title=excluded.title,
artist=excluded.artist,duration=excluded.duration,format=excluded.format,quality=excluded.quality,size=excluded.size,media_type=excluded.media_type,source=excluded.source,updated_at=excluded.updated_at`,
		storageKey, entry.FileID, entry.Title, entry.Artist, entry.Duration, entry.Format, entry.Quality, entry.Size, mediaType, entry.Source)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM audio_fingerprints WHERE cache_key=?`, storageKey); err != nil {
		return err
	}
	if err := putAudioFingerprint(ctx, tx, storageKey, entry.Artist, entry.Title, entry.Duration); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) deleteCachedAudio(ctx context.Context, key string) {
	_, _ = s.db.ExecContext(ctx, `DELETE FROM audio_cache WHERE cache_key=?`, audioStorageKey(key))
}

// fingerprintCandidate is one cache key registered for a track's artist+title hash.
type fingerprintCandidate struct {
	CacheKey        string
	DurationSeconds int
}

// putAudioFingerprint records the artist+title hash aliasing a cache key so that the same
// track found through another source (search, another link) reuses the cached file.
func putAudioFingerprint(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, cacheKey, artist, title, duration string) error {
	fingerprint := trackFingerprint(artist, title)
	if fingerprint == "" {
		return nil
	}
	_, err := db.ExecContext(ctx, `INSERT INTO audio_fingerprints(fingerprint,cache_key,duration_seconds,updated_at)
VALUES(?,?,?,unixepoch()) ON CONFLICT(fingerprint,cache_key) DO UPDATE SET duration_seconds=excluded.duration_seconds,updated_at=unixepoch()`,
		fingerprint, cacheKey, parseDurationSeconds(duration))
	return err
}

// audioFingerprintKeys returns logical keys for the requested encoding before limiting candidates.
// Callers still verify the cached entry and duration before trusting a candidate.
func (s *store) audioFingerprintKeys(ctx context.Context, artist, title, format, quality string) []fingerprintCandidate {
	if s == nil || s.db == nil {
		return nil
	}
	fingerprint := trackFingerprint(artist, title)
	if fingerprint == "" {
		return nil
	}
	suffix := audioStorageKey(":" + strings.ToLower(format) + ":" + strings.ToLower(quality))
	rows, err := s.db.QueryContext(ctx, `SELECT f.cache_key,f.duration_seconds
FROM audio_fingerprints f JOIN audio_cache c ON c.cache_key=f.cache_key
WHERE f.fingerprint=? AND c.format=? COLLATE NOCASE AND c.quality=? COLLATE NOCASE
  AND substr(c.cache_key,-length(?))=?
ORDER BY f.updated_at DESC LIMIT 8`, fingerprint, format, quality, suffix, suffix)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var candidates []fingerprintCandidate
	for rows.Next() {
		var candidate fingerprintCandidate
		if err := rows.Scan(&candidate.CacheKey, &candidate.DurationSeconds); err != nil || candidate.CacheKey == "" {
			continue
		}
		candidate.CacheKey = strings.TrimSuffix(candidate.CacheKey, mp3BitrateCacheSuffix)
		candidates = append(candidates, candidate)
	}
	return candidates
}

func (stats statsSnapshot) cacheHitRatio() float64 {
	if stats.DeliveredTracks == 0 {
		return 0
	}
	return float64(stats.CachedDeliveries) / float64(stats.DeliveredTracks)
}

// A cancelled request can still have a positive Telegram response. Never
// retry media for a metrics failure, or sacrifice its recovery checkpoint.
func (s *store) recordTracks(r *deliveryReceipt, count int, cached bool) {
	if s == nil {
		return
	}
	if count > 0 {
		if err := s.saveTrackCounts(r, count, cached); err == nil {
			return
		} else {
			log.Printf("Сохранить статистику выдачи треков: %v", err)
		}
	}
	if r != nil {
		if err := r.saveLocked(); err != nil {
			log.Printf("Сохранить подтверждение доставки %d: %v", r.id, err)
			r.failed = true
		}
	}
}

func (s *store) saveTrackCounts(r *deliveryReceipt, count int, cached bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if r != nil {
		if err := r.write(ctx, tx); err != nil {
			return err
		}
	}
	hits := 0
	if cached {
		hits = count
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO counters(name,value) VALUES
 ('delivered_tracks',?), ('delivered_tracks_cached',?)
 ON CONFLICT(name) DO UPDATE SET value=value+excluded.value`, count, hits); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) increment(ctx context.Context, name string) {
	s.incrementBy(ctx, name, 1)
}

func (s *store) incrementBy(ctx context.Context, name string, delta int64) {
	_, _ = s.db.ExecContext(ctx, `INSERT INTO counters(name,value) VALUES(?,?)
ON CONFLICT(name) DO UPDATE SET value=value+excluded.value`, name, delta)
}

// counters returns every row of the counters table keyed by counter name.
func (s *store) counters(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name,value FROM counters`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]int64)
	for rows.Next() {
		var name string
		var value int64
		if err := rows.Scan(&name, &value); err != nil {
			return nil, err
		}
		result[name] = value
	}
	return result, rows.Err()
}

// metadata returns the value stored under name in the metadata table or "" when absent.
func (s *store) metadata(ctx context.Context, name string) string {
	var value string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE name=?`, name).Scan(&value); err != nil {
		return ""
	}
	return value
}

func (s *store) setMetadata(ctx context.Context, name, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO metadata(name,value) VALUES(?,?)
ON CONFLICT(name) DO UPDATE SET value=excluded.value`, name, value)
	return err
}

// cookieAlertTime returns the persisted time of the last stale-cookie alert or the zero time.
func (s *store) cookieAlertTime(ctx context.Context) time.Time {
	unix, err := strconv.ParseInt(s.metadata(ctx, cookieAlertMetadataKey), 10, 64)
	if err != nil || unix <= 0 {
		return time.Time{}
	}
	return time.Unix(unix, 0)
}

func (s *store) stats(ctx context.Context) (statsSnapshot, error) {
	var snapshot statsSnapshot
	var started string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE name='started_at'`).Scan(&started); err == nil {
		var unix int64
		_, _ = fmt.Sscan(started, &unix)
		snapshot.StartedAt = time.Unix(unix, 0)
	}
	counters, err := s.counters(ctx)
	if err != nil {
		return snapshot, err
	}
	snapshot.counters = counters
	snapshot.DeliveredTracks = counters["delivered_tracks"]
	snapshot.CachedDeliveries = counters["delivered_tracks_cached"]
	snapshot.DownloadsOK = counters["downloads_ok"]
	snapshot.DownloadsPartial = counters["downloads_partial"]
	snapshot.DownloadsFailed = counters["downloads_failed"]
	snapshot.CacheHits = counters["cache_hits"]
	snapshot.Searches = counters["searches"]
	snapshot.RateLimited = counters["rate_limited"]
	snapshot.QueueRejected = counters["queue_rejected"]
	snapshot.CookieErrors = counters["youtube_cookie_errors"]
	snapshot.Cancelled = counters["downloads_cancelled"]
	snapshot.TooLarge = counters["downloads_too_large"]
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&snapshot.UniqueUsers); err != nil {
		return snapshot, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM audio_cache`).Scan(&snapshot.CachedTracks); err != nil {
		return snapshot, err
	}
	return snapshot, nil
}

// runCleanup keeps retention active on installations that run without restarts.
func (s *store) runCleanup(ctx context.Context, ttl, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := s.cleanup(checkCtx, ttl)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("Периодическая очистка SQLite: %v", err)
			}
		}
	}
}

func (s *store) cleanup(ctx context.Context, ttl time.Duration) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM telegram_users WHERE updated_at <= ?`, time.Now().Add(-telegramUsernameTTL).Unix()); err != nil {
		return err
	}
	if ttl <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM audio_cache WHERE updated_at < ?`, time.Now().Add(-ttl).Unix())
	if err == nil {
		_, err = s.db.ExecContext(ctx, `DELETE FROM audio_fingerprints WHERE updated_at < ?`, time.Now().Add(-ttl).Unix())
	}
	if err == nil {
		_, err = s.db.ExecContext(ctx, `DELETE FROM download_history WHERE created_at < ?`, time.Now().Add(-90*24*time.Hour).Unix())
	}
	if err == nil {
		_, err = s.db.ExecContext(ctx, `DELETE FROM telegram_updates WHERE status='done' AND updated_at < ?`, time.Now().Add(-7*24*time.Hour).Unix())
	}
	if err == nil {
		_, err = s.db.ExecContext(ctx, `DELETE FROM media_stage_samples WHERE created_at < ?`, time.Now().Add(-30*24*time.Hour).Unix())
	}
	if err == nil {
		// Seek the first expired ID rather than building a 50,000-entry
		// exclusion list on the single SQLite connection. Gaps are allowed;
		// with 50,000 or fewer rows the subquery returns NULL and deletes none.
		_, err = s.db.ExecContext(ctx, `DELETE FROM media_stage_samples WHERE id <= (
   SELECT id FROM media_stage_samples ORDER BY id DESC LIMIT 1 OFFSET 50000
  )`)
	}
	if err == nil {
		err = s.pruneErrorReports(ctx, time.Now().Add(-errorReportRetention))
	}
	return err
}

// A no-op write statement checks write access even on an idle bot and never
// modifies an update. Real queue failures are additionally tracked by the poller.
func (s *store) queueWritable(ctx context.Context) bool {
	_, err := s.db.ExecContext(ctx, `UPDATE telegram_updates SET updated_at=updated_at WHERE 0`)
	return err == nil
}

func (s *store) persistUpdate(ctx context.Context, update tgbotapi.Update) (bool, error) {
	received := time.Now().UnixMilli()
	payload, err := json.Marshal(update)
	if err != nil {
		return false, err
	}
	result, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO telegram_updates(update_id,payload,status,priority,created_at,updated_at,received_at_ms)
VALUES(?,?,'pending',?,unixepoch(),unixepoch(),?)`, update.UpdateID, payload, priorityUpdate(update), received)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

// Each lane has exactly one feeder. Mark its next update before handing it to a
// worker; interrupted or failed deliveries are restored at process startup.
func (s *store) takeDispatchJob(ctx context.Context, priority bool) (next dispatchJob, found bool, err error) {
	failed := &s.normalReadFailed
	if priority {
		failed = &s.priorityReadFailed
	}
	defer func() {
		if ctx.Err() == nil {
			failed.Store(err != nil)
		}
	}()
	for {
		var payload []byte
		var id int
		var received int64
		err := s.db.QueryRowContext(ctx, `SELECT update_id,payload,received_at_ms FROM telegram_updates
WHERE status='pending' AND priority=? AND dispatched=0 ORDER BY update_id LIMIT 1`, priority).Scan(&id, &payload, &received)
		if errors.Is(err, sql.ErrNoRows) {
			return next, false, nil
		}
		if err != nil {
			return next, false, err
		}
		// Decode into a fresh value: malformed JSON can partially populate fields.
		var u tgbotapi.Update
		bad := json.Unmarshal(payload, &u) != nil || u.UpdateID != id || priorityUpdate(u) != priority
		query := `UPDATE telegram_updates SET dispatched=1 WHERE update_id=? AND status='pending' AND dispatched=0`
		if bad {
			query = `UPDATE telegram_updates SET status='quarantined',updated_at=unixepoch() WHERE update_id=? AND status='pending' AND dispatched=0`
		}
		result, err := s.db.ExecContext(ctx, query, id)
		if err != nil {
			return next, false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return next, false, err
		}
		if n != 1 {
			return next, false, errors.New("не удалось изменить состояние записи очереди")
		}
		if !bad {
			job := dispatchJob{update: u}
			if received > 0 {
				job.received = time.UnixMilli(received)
			}
			return job, true, nil
		}
		log.Printf("Изолирован Telegram update %d: не удалось проверить сохранённые данные", id)
	}
}

func (s *store) quarantinedUpdates(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM telegram_updates WHERE status='quarantined'`).Scan(&n)
	return n, err
}

// Old binaries kept the full JSON after acknowledgement. Walk the status/ID
// index once, bounding each write transaction and skipping already cleared rows.
// A failed batch can be retried on the next startup without changing expiry.
func (s *store) clearCompletedPayloads(ctx context.Context) error {
	for first := int64(math.MinInt64); ; {
		var last sql.NullInt64
		err := s.db.QueryRowContext(ctx, `SELECT max(update_id) FROM (
 SELECT update_id FROM telegram_updates
 WHERE status='done' AND update_id>=? AND length(payload)>0
 ORDER BY update_id LIMIT 500)`, first).Scan(&last)
		if err != nil || !last.Valid {
			return err
		}
		_, err = s.db.ExecContext(ctx, `UPDATE telegram_updates SET payload=x''
WHERE status='done' AND update_id BETWEEN ? AND ? AND length(payload)>0`, first, last.Int64)
		if err != nil || last.Int64 == math.MaxInt64 {
			return err
		}
		first = last.Int64 + 1
	}
}

func (s *store) restorePersistedUpdates(ctx context.Context) error {
	if err := s.clearCompletedPayloads(ctx); err != nil {
		return fmt.Errorf("очистить данные завершённых обновлений: %w", err)
	}
	// Reclassify rows written by an older binary, which always had one lane.
	_, err := s.db.ExecContext(ctx, `UPDATE telegram_updates SET dispatched=0,
priority=CASE WHEN json_valid(CAST(payload AS TEXT)) THEN
(coalesce(json_extract(CAST(payload AS TEXT),'$.callback_query.data'),'') GLOB 'cancel_download:*'
OR coalesce(json_extract(CAST(payload AS TEXT),'$.callback_query.data'),'') GLOB 'inline_cancel:*') ELSE 0 END
WHERE status='pending'`)
	return err
}

func (s *store) pendingUpdates(ctx context.Context) ([]tgbotapi.Update, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM telegram_updates WHERE status='pending' ORDER BY update_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var updates []tgbotapi.Update
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		var update tgbotapi.Update
		if err := json.Unmarshal(payload, &update); err != nil {
			return nil, err
		}
		updates = append(updates, update)
	}
	return updates, rows.Err()
}

const completeUpdateSQL = `UPDATE telegram_updates SET status='done',payload=x'',updated_at=unixepoch()
WHERE update_id=? AND status='pending'`

// A confirmed personal message is the terminal side effect of this update.
// Commit it before the admin reply; the dispatcher's later ack is idempotent.
func (s *store) finishDirectNotice(ctx context.Context, updateID int, actor, target int64, details string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, completeUpdateSQL, updateID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO admin_audit(actor_id,action,target_id,details,created_at) VALUES(?,'msg',?,?,unixepoch())`, actor, target, details); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) finishUpdate(ctx context.Context, updateID int, success bool) error {
	query := `UPDATE telegram_updates SET updated_at=unixepoch() WHERE update_id=? AND status='pending'`
	if success {
		// The status trigger removes the receipt in this same statement.
		query = completeUpdateSQL
	}
	result, err := s.db.ExecContext(ctx, query, updateID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 1 {
		return err
	}
	// Only a previously completed update is an idempotent no-op. Explicit
	// discard runs before dispatch, so a missing row here is a queue error.
	var status string
	if err := s.db.QueryRowContext(ctx, `SELECT status FROM telegram_updates WHERE update_id=?`, updateID).Scan(&status); err != nil {
		return err
	}
	if status != "done" {
		return errors.New("не удалось подтвердить состояние обновления")
	}
	return nil
}

func (s *store) discardPendingUpdates(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM telegram_updates WHERE status='pending'`)
	return err
}
