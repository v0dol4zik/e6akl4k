package main

import (
	"context"
	"strings"
	"time"

	"musicbot/src/internal/locale"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// Keep version suffixes, punctuation and artist identity significant. This is
// a shortcut to a choice, not a way to infer an audio ID from a song name.
func exactHistoryTitle(query, artist, title string) bool {
	title = displayTrackTitle(artist, title)
	if strings.TrimSpace(title) == "" {
		return false
	}
	if prefix, rest, ok := splitArtistTitle(query); ok && strings.EqualFold(artist, prefix) {
		query = rest
	}
	return strings.EqualFold(strings.TrimSpace(title), query)
}

// Only the latest 50 rows for the sender are visited using the (user_id,id)
// index. Close the rows before asking SQLite for the few matching audio keys.
func (a *app) historyCandidates(ctx context.Context, userID int64, query string) []inlineCandidate {
	rows, err := a.store.db.QueryContext(ctx, `SELECT status,cache_key,title,artist FROM download_history
 WHERE user_id=? ORDER BY id DESC LIMIT 50`, userID)
	if err != nil {
		return nil
	}
	var keys []string
	for rows.Next() {
		var status, key, title, artist string
		if err := rows.Scan(&status, &key, &title, &artist); err != nil {
			rows.Close()
			return nil
		}
		if status == "delivered" && strings.HasPrefix(key, "youtube:") && exactHistoryTitle(query, artist, title) {
			keys = append(keys, key)
		}
	}
	if rows.Close() != nil || rows.Err() != nil || len(keys) == 0 {
		return nil
	}
	// This optional shortcut must not outlive its lookup budget while waiting
	// for SQLite. Do not populate the normal preference cache on a timeout.
	format, quality, pref := a.store.userPreference(ctx, userID)
	if ctx.Err() != nil {
		return nil
	}
	var out []inlineCandidate
	seen := make(map[string]bool)
	for _, key := range keys {
		parts := strings.Split(key, ":")
		if len(parts) != 4 || !youtubeIDPattern.MatchString(parts[1]) || !validDownloadOption(parts[2], parts[3]) || seen[parts[1]] {
			continue
		}
		if pref && (format != parts[2] || quality != parts[3]) {
			continue
		}
		entry, ok := a.store.cachedAudio(ctx, key, a.cfg.CacheTTL)
		if !ok || entry.FileID == "" || entry.Size > a.fileLimit() || entry.Format != parts[2] || entry.Quality != parts[3] {
			continue
		}
		if !exactHistoryTitle(query, entry.Artist, entry.Title) {
			continue
		}
		video := youtubeCandidate(parts[1])
		video.Title, video.Artist, video.Duration, video.Match = entry.Title, entry.Artist, entry.Duration, "exact"
		out = append(out, video)
		seen[parts[1]] = true
		if len(out) == 5 {
			break
		}
	}
	return out
}

func (a *app) offerHistoryResults(message *tgbotapi.Message, query, lang string, operation *mediaOperation) bool {
	userID := message.From.ID
	if !a.cfg.HistorySearch || a.store == nil || !inOwnPrivateChat(message, userID) {
		return false
	}
	if _, warm := a.searches.get(searchKey(query)); warm {
		return false
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(withMediaOperation(a.ctx, operation), 100*time.Millisecond)
	defer cancel()
	candidates := a.historyCandidates(ctx, userID, query)
	if len(candidates) == 0 || ctx.Err() != nil {
		return false
	}
	logMediaStageContext(ctx, "search_lookup", "youtube", started, 0, true, "mode", "history_search")
	a.showSearchCandidates(withMediaOperation(a.ctx, operation), operation, userID, userID, lang, nil, false, candidates, query)
	return true
}

// Only the random scoped selection key leaves the process. Do not retain the
// query in the receipt, the search cache or a callback_data field.
func (a *app) searchBeyondHistory(cb *tgbotapi.CallbackQuery) {
	id := cb.From.ID
	if !a.cfg.HistorySearch || !inOwnPrivateChat(cb.Message, id) {
		return
	}
	key := strings.TrimPrefix(cb.Data, "ytmore:")
	item, ok := a.getURL(key, id, id)
	lang := a.langOrDefault(id)
	if !ok || item.moreQuery == "" {
		a.sendText(id, locale.Text("action_unavailable", lang), "", nil)
		return
	}
	if !a.allowUserRequest(id, id, lang) {
		return
	}
	if _, ok := a.popURL(key, id, id); !ok {
		return
	}
	op := a.currentTiming(id).begin("single", "text")
	a.presentSearchResults(op, id, id, item.moreQuery, lang, cb.Message, false, 0)
}
