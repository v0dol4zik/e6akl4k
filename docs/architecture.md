# Architecture

## Request flow

```mermaid
flowchart TD
    TG[Telegram Bot API] --> UD[Persistent update dispatcher]
    UD --> H[Message and inline handlers]
    H --> RL[Rate limiter]
    RL --> Q{Job type}
    Q -->|Preview or search| L[Lookup workers]
    Q -->|Track or playlist| D[Download workers]
    Q -->|ZIP| A[Archive worker]
    L --> Y[yt-dlp]
    D --> Y
    Y --> F[local file or ffmpeg conversion]
    F --> DB[(SQLite cache and state)]
    A --> Z[Split ZIP archives]
    DB --> SEND[Telegram delivery]
    Z --> SEND
```

Incoming Telegram updates are committed to SQLite before dispatch and removed after successful handling. This allows unprocessed updates to survive a restart.

Heavy downloads, quick lookups, archive creation, and Telegram update handling have independent concurrency controls. Identical concurrent requests are coalesced into a single download, while a per-user guard prevents one user from starting multiple heavy jobs.

## Project structure

Go module and deployment files stay at the repository root. Build the bot with
`go build -o musicbot ./src/bot`; run tests with `go test ./...` from the root.

| Directory | Responsibility |
| --- | --- |
| `src/bot/` | Entry point, Telegram handlers, source orchestration, delivery and SQLite state. |
| `src/internal/settings/` | Environment configuration and limits. |
| `src/internal/queue/` | Concurrency gates, FIFO admission and rate limiting. |
| `src/internal/locale/` | Russian and English message catalog. |
| `src/internal/telegram/` | Bot API request deadlines, retry rules and credential redaction. |
| `src/internal/extractors/` | Embedded Python payloads, separated by service: `vk/`, `yandex/`, `newgrounds/` and `shazam/`. |

Application files are relative to `src/bot/` in the table below; shared modules are shown with full paths.

| File | Responsibility |
| --- | --- |
| `runtime.go` | Startup, polling, configuration loading, and graceful shutdown. |
| `src/internal/settings/config.go` | Typed and validated environment configuration. |
| `main.go` | Telegram handlers and file delivery. |
| `workflows.go` | Previews, searches, playlist ranges, and shared caching. |
| `resolver.go` | Safe oEmbed and Open Graph link resolution. |
| `store.go` | SQLite languages, observed Telegram users, cache, roles, audit, samples, updates, and history. |
| `admin.go` | Owner/admin authorization, moderation commands, `/perf`, and audit views. |
| `download_trace.go` | Redacted administrator download diagnostics. |
| `error_report.go` | Deduplicated, redacted forwarding of user-facing errors to the cache or error chat, with report IDs, expected/real classification, and spike alerts. |
| `error_report_store.go` | SQLite storage of error reports for the buttons, the digest, and the status message. |
| `error_report_actions.go` | Administrator buttons under a report: retry, fixed-and-notify, and a developer copy. |
| `error_digest.go` | Silent periodic digest of expected errors. |
| `status_monitor.go`, `cookie_check.go` | Pinned status, component alerts, and serialized authentication/full-media cookie checks with atomic file-bound results. |
| `buildinfo.go` | Bot revision from Docker build arguments, `git archive` or native Go VCS metadata, and the cached `yt-dlp` version. |
| `export.go` | `/export` and preview-button tracklists as "Artist - Title" lines or a `.txt` file. |
| `export_sources.go` | Deezer and Yandex Music public API tracklists and single tracks of other streaming services. |
| `tracklist.go` | Downloads of Deezer and Yandex Music collections and pasted "Artist - Title" lists: every selected track is searched on YouTube and its best match downloaded within the playlist batches. |
| `cover.go` | `/cover` artwork from music APIs (largest CDN rendition first) or `yt-dlp` thumbnails, with square selection and lossless PNG Topic cropping; sent as a document to keep full quality. |
| `lastfm.go` | `/lastfm` profile linking, recent, loved and top track lists from the last.fm API, and a YouTube search for a picked track. |
| `recognition.go`, `shazam.go`, `src/internal/extractors/shazam/shazam_recognize.py` | Bounded Telegram voice download or confined read-only local Bot API file access, local decoding and Shazam fingerprint recognition, followed by a YouTube search and MP3 delivery. |
| `notify.go` | Admin-only `/msgall` broadcasts with preview and confirmation, `/msg <tg_id>` direct notices, and the per-user `/notify` mute switch. |
| `media_metrics.go` | Bounded stage-sample recorder and performance aggregation. |
| `upload_progress.go` | Throttled status and multipart upload progress. |
| `support_notice.go` | Throttled post-download support message and persistent opt-out. |
| `search_rank.go` | Search normalization, confidence scoring, and version penalties. |
| `src/internal/queue/queue.go`, `cache_flights.go` | Queues, rate limits, and request deduplication. |
| `app_state.go` | One-time actions and active jobs. |
| `bot_ui.go` | Keyboards, URL validation, and formatting. |
| `inline.go` | Inline state, result text, and YouTube link parsing. |
| `inline_handlers.go` | Inline answers, downloads, and editing the sent message into audio. |
| `newgrounds.go`, `src/internal/extractors/newgrounds/newgrounds_extractor.py` | Direct audio extraction for current Newgrounds pages, bounded browser proofs, and isolated plugin/cookie files. |
| `downloader.go` | `yt-dlp`, metadata, playlist ranges, and output files. |
| `album_zip_cache.go` | Optional in-memory reuse of one confirmed YouTube ZIP document by the same private recipient; does not cache individual tracks. |
| `archive.go` | ZIP creation and splitting; each track is deleted as soon as it is packed. |
| `disk_budget.go` | Disk reservations for playlist batches and the byte-based ZIP batch size. |
| `health.go` | `/healthz`, Docker readiness (`/readyz`), `/metrics`, and disk monitoring. |
| `src/internal/locale/locales.go` | Russian and English interface copy. |
| `bootstrap.sh` | One-time setup for Docker, cookie files, and persistent storage. |
| `deploy.sh`, `rollback.sh` | Versioned deployment, SQLite backup, health verification, and rollback. |

All searches and downloads go through `yt-dlp`. Private text searches and inline searches query YouTube; supported direct-source links, including Newgrounds audio pages and Yandex Music tracks with a valid Yandex session, keep their original source through preview, format selection, inline results, download, and the extractor/track-ID cache; links to Spotify, Apple Music, Deezer, and Tidal tracks are resolved to a title and then searched on YouTube. Playlist, album, and artist links of these services are never searched as one track: a Deezer collection is read through the service API and offered with range buttons like a playlist, while Yandex Music keeps its original source through the embedded extractor, and each selected track is then searched on YouTube by artist and title and downloaded in the same batches (`tracklist.go`). A private message of two or more "Artist - Title" lines is handled the same way; other collections get a hint to send single tracks. A service that answers HTTP 451 from the server's country (Yandex Music outside the CIS) and a link that opens the service home page are explained instead of searching the page title; `YANDEX_PROXY` routes only Yandex Music site and API requests through a proxy with a CIS exit. Downloads write bounded `.part` files and resume interrupted transfers. Native MP3 files use passthrough preparation; `ffmpeg` remains responsible for formats that require conversion.

Each media stage emits a structured `media_stage` log and a secret-free bounded SQLite sample. A request's `trace_id` and `request_mode` follow preview, queue, source, Telegram and total/first-delivery logs. `/perf` separates format/quality, reports successful P50/P95 using nearest rank, and shows failed P95 separately. Source stages without a transport mode retain the request mode in SQLite. Prometheus keeps the existing series and adds format/quality variant series. `/log` runs one real MP3 320 workflow with the same trace ID and returns a redacted trace. Multipart readers report throttled byte progress without unbounded Telegram edits.

yt-dlp markers distinguish process startup/extraction and thumbnail preparation (`source_extract`, until `before_dl`), audio transfer (`source_transfer`, until download progress `finished`) and postprocessing (`source_postprocess`, until `after_move`). Each pipe has its own bounded line buffer; no signed media URL is retained by this parser. A local WAV/MP3 integration test checks the actual CLI marker semantics without contacting a media service. `source_download` remains the combined stage, so parallel timings must be read as overlapping intervals. `request_processing` subtracts the interval between preview completion and the download action, while `request_total` includes it.

Single YouTube WebM/Opus downloads can start MP3 encoding (BEST, 128 or 320 kbps) during transfer. The download and archive gates determine whether a separate decoder feeds the encoder through a self-describing NUT pipe (float PCM, no intermediate audio file). If either process fails, the source digest changes or the MP3 fails verification, the bot converts the completed original locally. For 128 and 320 kbps, both paths verify the requested bitrate before replacing the output. On successful encoding the processor writes tags and the JPEG in one FFmpeg stream copy into a temporary file before replacing the verified MP3. Chapters or a mux error select the normal yt-dlp processors. A background WebP conversion never changes the provider's availability deadline. See [configuration](configuration.md) for the opt-in encoder build and timing semantics.

Before probing a single YouTube URL, the bot checks its canonical video/format/quality cache key. With a chosen or saved format, `YOUTUBE_SINGLE_EXTRACT` skips a full preview and lets one yt-dlp process obtain metadata, enforce a duration/live filter before transfer, download, and embed metadata and artwork. A rejected oversized item gets a metadata-only probe to retain lighter-format buttons. No signed URL is reused between anonymous and cookie sessions. When a full preview is needed, its single-track metadata can still skip the downloader's extra probe for ten minutes, after checking video identity, duration, age and live status. Unknown formats, playlist links with `list`, other sources and old previews retain their normal checks.

`batch_download.go` prepares up to three unique tracks with independent sessions, manifests and fallback state, under the global download gate with a disk reservation for each source writer. `source_flights.go` deduplicates simultaneous YouTube sources across ordinary links, batches and tracklists; each recipient receives hard links in a private session, so cleanup cannot remove another recipient's file. The source process is cancelled when no recipients remain. `track_pipeline.go` implements ordered preparation with backpressure. Optional early batch delivery holds at most three tracks in preparation or delivery. Album delivery remains the default. Cache hits are delivered ahead of fresh batch preparation.

## Cache behavior

The primary cache stores Telegram `file_id` values in SQLite. A repeated request can therefore be delivered through Telegram without downloading or converting the track again. Cache entries expire after `CACHE_TTL`, which defaults to 180 days.

An optional private cache channel lets inline mode obtain a reusable `file_id` before answering the first user. Without that channel, regular deliveries are still cached after their first successful send.

Newgrounds links accept only the bare or `www.newgrounds.com` host and `/audio/listen/<numeric-id>` path, with no credentials or explicit port. HTTP, scheme-free, trailing-slash, query, and fragment variants become a canonical HTTPS audio-page URL. Artist metadata falls back to the Newgrounds uploader. User profiles, games, movies, collections, and CDN media URLs are outside this integration. A temporary embedded `yt-dlp` plugin reads `og:audio` and the modern player duration; media and thumbnail URLs are restricted to the HTTPS Newgrounds audio/artwork CDNs. An NG Guard 403 gets a bounded SHA-256/Argon2id browser proof through fixed HTTPS endpoints without redirects or remote code execution, followed by one retry with temporary cookies. Neither the plugin nor guard cookies persist. URL detection reads complete subdomains and rejects matches embedded in another hostname or credentials before host validation.

Every `yt-dlp` process receives an isolated temporary copy of the current `cookies.txt`, read afresh when the process is prepared. The source file remains read-only inside the container; replacing it does not affect copies already in use. Cookie status requires both a private authenticated Watch Later response and a full signed-in test audio download without anonymous or cache fallback. One metadata value stores the result, timestamp, file SHA-256 and checker version atomically; changed files, legacy results and expired successes cannot produce green status.

## Delivery constraints

- The official Telegram Bot API accepts bot uploads up to 50 MiB; an optional local Bot API server raises the limit to 2000 MiB. A track over the limit gets buttons with lighter formats that fit instead of an error.
- Telegram's music player supports MP3 and M4A; FLAC and OGG are sent as documents.
- ZIP archives are split automatically, but every individual file must still fit within Telegram's limit.
- Long individual playlists with unique YouTube IDs and searched tracklists use `playlist_stream.go`. Workers prepare up to ten positions ahead of the ordered consumer, including across album boundaries. It sends the first two positions together and then up to ten at a time. Resuming skips confirmed positions before source work. Repeated YouTube IDs retain the part-local alias map.
- Native playlists use one fresh flat listing per request up to the export limit. After the initial pair, individual parts of six or more positions can use two independent ranges under the same part disk reservation. VK Music stays sequential. Each range gets its own download slot, manifest and source verification. ZIP delivery keeps the existing part sizes and archive gate. Cancellation waits for workers and cleans up unsent files.
- Fresh, complete, non-live single-track previews on SoundCloud, Bandcamp, Mixcloud, Audiomack, Newgrounds and OK can skip a second probe when the exact URL, extractor and media ID agree. Provider-specific request delays and retries still apply.
- Telegram `file_id` values belong to one bot and cannot be transferred to a different bot token.

### Delivery recovery

While a download update is pending, SQLite keeps the selection and Telegram-confirmed positions in `delivery_receipts`. The dispatcher serializes normal updates by owner. On restart a fresh handler can resume the selection without the original in-memory button key. It skips confirmed positions, not file IDs, so intentional repetitions survive. A successful group or ZIP acknowledges its positions together. Completing or discarding the update removes its receipt. A manual cancellation completes the update and is not a request to resume.

This is not exactly-once transport. If Telegram delivered a file but no response arrived, or the process died before the receipt became durable, the unconfirmed position may be retried. Playlist changes at the upstream source can also affect positions without a saved playlist snapshot.
