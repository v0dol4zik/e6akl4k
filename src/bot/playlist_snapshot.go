package main

import (
	"context"
	"strings"

	"musicbot/src/internal/locale"
)

type playlistTrack struct {
	ID, Title, Artist string
	Seconds           int
	zipReusable       bool // transient; never trust a persisted receipt as a fresh preview
}

// A snapshot fixes the user's selected positions even if YouTube edits the
// playlist later. Missing/private entries retain their position and fail alone.
func youtubePlaylistSnapshot(rawURL string, info *mediaInfo) []playlistTrack {
	host := sourceHost(rawURL)
	if host != "youtu.be" && host != "youtube.com" && !strings.HasSuffix(host, ".youtube.com") {
		return nil
	}
	tracks := make([]playlistTrack, min(len(info.Entries), maxExportTracks))
	for i, entry := range info.Entries[:len(tracks)] {
		if entry == nil {
			continue
		}
		title, artist, _ := entry.resultMetadata()
		tracks[i] = playlistTrack{Title: title, Artist: artist, Seconds: int(entry.Duration)}
		if singleYouTubeID("https://youtu.be/"+entry.ID) == entry.ID && entry.ID != "" {
			tracks[i].ID = entry.ID
			tracks[i].zipReusable = (info.Availability == "" || info.Availability == "public") &&
				tracks[i].Seconds > 0 && !entry.IsLive &&
				(entry.LiveStatus == "" || entry.LiveStatus == "not_live" || entry.LiveStatus == "was_live") &&
				(entry.Availability == "" || entry.Availability == "public")
		}
	}
	return tracks
}

func hasPlaylistSnapshot(preview mediaPreview, start, end int) bool {
	return start >= 1 && end >= start && end <= len(preview.PlaylistSnapshot)
}

func (track playlistTrack) item(direct bool) pendingURL {
	rawURL := "https://www.youtube.com/watch?v=" + track.ID
	return pendingURL{URL: rawURL, Preview: mediaPreview{URL: rawURL, SourceID: track.ID, Title: track.Title, Artist: track.Artist,
		DurationSeconds: track.Seconds, Duration: secondsToHMS(track.Seconds), Extractor: "youtube", TrackCount: 1, direct: direct}}
}

func (a *app) oversizedSnapshotTracks(ctx context.Context, pending pendingURL, start, end int, format, quality string) []downloadResult {
	if !hasPlaylistSnapshot(pending.Preview, start, end) {
		return nil
	}
	var results []downloadResult
	for position := start; position <= end; position++ {
		track := pending.Preview.PlaylistSnapshot[position-1]
		if track.ID == "" {
			continue
		}
		item := track.item(a.cfg.YouTubeSingleExtract)
		if result, oversized := a.downloader.oversizedPreview(item, format, quality); oversized {
			// A measured file that already fits wins over a rough estimate.
			if _, cached := a.cachedPlaylistResult(ctx, pending, item, format, quality); !cached {
				result.Position = position
				results = append(results, result)
			}
		}
	}
	return results
}

// If every selected track is known to be too large, skip the ZIP/individual choice.
func (a *app) playlistSelectionOversized(pending pendingURL, format, quality string) bool {
	if !pending.Preview.IsPlaylist || len(pending.Batch) > 0 {
		return false
	}
	start, count := max(pending.RangeStart, 1), selectedTrackCount(pending)
	return count > 0 && len(a.oversizedSnapshotTracks(a.ctx, pending, start, start+count-1, format, quality)) == count
}

func (a *app) downloadSnapshotRange(ctx context.Context, pending pendingURL, format, quality, lang string, start, end int, queued func(int)) ([]downloadResult, error) {
	tracks := pending.Preview.PlaylistSnapshot
	results := make([]downloadResult, end-start+1)
	var items []pendingURL
	var positions []int
	for position := start; position <= end; position++ {
		track := tracks[position-1]
		i := position - start
		if pending.Delivery == "zip" && receiptFrom(ctx).sent(position) {
			continue // Keep the original position, but don't download an acknowledged part again.
		}
		if track.ID == "" {
			results[i] = downloadResult{Title: track.Title, Error: locale.Text("playlist_track_unavailable", lang)}
			continue
		}
		item := track.item(a.cfg.YouTubeSingleExtract)
		if cached, ok := a.cachedPlaylistResult(ctx, pending, item, format, quality); ok {
			results[i] = cached
			continue
		}
		if result, oversized := a.downloader.oversizedPreview(item, format, quality); oversized {
			results[i] = result
			continue
		}
		item.Delivery = pending.Delivery
		items = append(items, item)
		positions = append(positions, i)
	}
	downloaded, err := a.downloadConcurrent(ctx, items, format, quality, queued)
	if err != nil && len(downloaded) == 0 {
		return nil, err
	}
	for i, result := range downloaded {
		if i < len(positions) {
			results[positions[i]] = result
		}
	}
	last := pending.RangeEnd
	if last <= 0 {
		last = pending.Preview.TrackCount
	}
	for i := range results {
		results[i].Position, results[i].Total = start+i, last
	}
	return results, err
}
