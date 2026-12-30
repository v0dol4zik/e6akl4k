# Changelog

All notable changes to this project are documented in this file.

The project uses calendar-based versions in the form `vYYYY.MM.DD`; an additional numeric component distinguishes multiple releases on the same day.

## [Unreleased]

### Upgrade

- SQLite schema 3 adds timing and correlation fields for media requests. Back up the database before upgrading. Keep a rollback image that supports schema 3.

### Performance

- Prepare YouTube playlist ZIPs that fit in a single batch with bounded per-track workers, including exact local cache hits. Keep the requested archive even if fewer than 11 tracks are available. Show preparation, local copies, packaging and upload separately in `/perf last`.
- Report the observed Deno call count and longest invocation in `/perf last` without adding concurrent track times together.
- Optionally resend a complete YouTube playlist ZIP by Telegram file ID for the same private recipient and exact selection. Forget it on history clear or restart (`ALBUM_ZIP_CACHE=false` by default).
- Optionally reuse exact YouTube files via the local Bot API for ZIP archives. Use the regular download queue and package only size-checked private copies (`LOCAL_ZIP_CACHE=false` by default).
- Coalesce concurrent previews of identical SoundCloud short links. Resolve later visits again and keep different query strings separate.
- Offer optional private exact-title matches from the sender’s own recent YouTube downloads. Keep full search available and shared search pages independent (`HISTORY_SEARCH=false` by default).
- Trim SQLite stage metrics by the first expired row ID instead of materializing a list of 50,000 retained IDs. Keep the same age and count limits.
- Start text lookups while Telegram acknowledges the search status. Send choices directly for a warm page without a separate progress message.
- Let private `/help` and `/settings` use an available update worker during an active download. Keep pending actions in order and leave the delivery receipt untouched.
- Prepare a second batch cover only when a spare lookup slot is available. Send covers and report failures in input order.
- Release the shared download slot before sending a private tag edit. Keep a separate bounded upload slot and the disk reservation through delivery.
- Reuse the Shazam client within one voice message, retaining early agreement and quiet-recording retries.
- Optionally deliver the first pair of tracks early for eligible 3–10 track selections (`SHORT_PLAYLIST_STREAM=true`). Preserve album grouping by default.
- Reserve in-memory probe entries for reusable downloads. YouTube dumps and duplicate refreshes no longer evict other sources.
- Use lightweight YouTube metadata for eligible links in a batch before format selection. Retain the lookup limit, full probe fallback and delivery order.
- Limit single YouTube downloads to one minute before first progress across retries and 30 seconds without further data. Leave active transfers and postprocessing alone. Cancel Yandex backoffs promptly and skip retries that cannot fit the request deadline.
- Decode single YouTube WebM/Opus tracks in a separate process for MP3 when the download and archive queues are otherwise idle. Set `YOUTUBE_MP3_SPLIT=false` to keep one process. Optional amd64 builds (`BUILD_FAST_LAME=1`) can include a private LAME 3.100 for x86-64-v3 hosts without replacing the system library.
- Prepare WebP artwork during existing availability waits. Write MP3 tags and JPEG artwork in one stream-copy pass when possible. Keep the standard processors for chapters and fallbacks.
- Show HTTP timings for uncached YouTube searches and MP3 extraction in `/perf last`, including cache reads, Deno and PO token calls when observed. Separate response headers from the first data block on unambiguous HTTP transfers.
- Precompile the pinned yt-dlp release in Docker to reduce startup time for searches and downloads. For single YouTube downloads, `/perf last` now shows startup and metadata retrieval, format selection, and file and cover preparation separately from the transfer.
- Break down single YouTube transfer and MP3 processing time in `/perf last`. Distinguish estimated availability waits from time to the first data block, and show search attempts, file details and effective streaming encode speed.
- Overlap single YouTube WebM/Opus downloads with MP3 encoding for BEST, 128 and 320 kbps. Verify the input, MP3 duration and any requested fixed bitrate. On failure, process the finished file without downloading it again. `/perf last` reports the overlap within transfer time.
- Share matching YouTube searches across chat, inline, recognition and tracklists. Repeat searches reuse candidates for five minutes and rank them separately for each caller. `/perf last` distinguishes cached searches from cached audio.
- Reuse the selected YouTube identity after search and recognition, including inline results. The regular path skips an extra metadata probe.
- Measure from local update receipt through delivery and separate time waiting on choices. Admins can inspect their own last attempt with `/perf last` in private.

### Fixed

- Preserve an explicit YouTube sign-in challenge if the alternate client subsequently receives a media 403 for the same track. Keep the existing retry limit, session and PO provider requirements.
- Reuse confirmed ZIPs for generated YouTube Music albums marked unlisted when the requested and extracted album IDs match. Keep restrictions on individual tracks and ordinary unlisted playlists.
- Avoid repeating an exact artist prefix in Telegram track titles, captions and filenames. Keep version suffixes and the original metadata for matching.
- Direct VK clips and videos that require sign-in now retry with the configured VK session. The retry checks download and repost permissions before exposing audio, including cached inline results. Public videos still work without cookies.

## [v2026.12.14] - 2026-12-14

### Before upgrading from v2026.08.14

- Keep a verified copy of the active SQLite database and your configuration. Review the [deployment guide](docs/deployment.md) before starting a new image. A container rollback does **not** undo a database migration.
- After updating the checkout, rerun `./bootstrap.sh` if the new mounts or host tools are missing. Compose needs `cookies.txt`, `vk-cookies.txt` and `yandex-cookies.txt` even when those providers are unused. The latter two can be empty. Bootstrap preserves existing cookie files and no longer changes SSH settings.
- Check the actual `DATABASE_PATH` and keep `DROP_PENDING_UPDATES=false` to resume work. Startup migrates legacy databases to SQLite schema version 2. Cleared update payloads cannot be reconstructed from the migrated rows.
- Deploy the bot first. If switching from the cloud to the optional local Telegram Bot API, do that in a [separate deployment](docs/deployment.md#switching-to-a-local-telegram-bot-api-server) before raising the upload limit. Telegram restricts switching back for ten minutes.

### Music and search

- Added direct Yandex Music and VK Music track, album and playlist downloads with separate session files and provider-specific proxy options. Added Newgrounds audio links. Deezer collections and pasted tracklists can be matched on YouTube. The bot no longer treats an unsupported collection or a provider homepage as one track.
- Private voice messages can identify music with Shazam. A confident match returns MP3 320; uncertain matches offer a choice. Forwarded audio tags and duration can also drive a search.
- Added `/settings` for default format and quality, private `/history` for recent deliveries, `/export` for text tracklists, `/cover` for artwork and optional Last.fm lists. Users can unlink even with `LASTFM_API_KEY` unset, without creating a profile or subscribing to notifications.
- Search ranks alternate versions separately and retries shortened queries. Inline results show real metadata and properly formatted captions. Uncached results have a cancellable loading message instead of placeholder audio. New keystrokes supersede previous lookups.
- The interface follows the Telegram language until manually overridden. Added navigable help and a dismissible support notice. Unrelated group messages and commands addressed to other bots are ignored.

### Downloading and delivery

- Added multi-link batches, paginated playlist ranges, ordered delivery, split ZIP archives and optional streaming of batch results. `MAX_PLAYLIST_TRACKS` defaults to 200 per selection; longer lists remain navigable. YouTube snapshots preserve positions and duplicate entries across playlist edits.
- YouTube single tracks can use a fast metadata preview followed by one extraction. Alias links share work, and cancelling one requester does not cancel the others. Added bounded parallel track preparation, configurable fragment concurrency, alternate YouTube clients, isolated cookie retries and an optional PO token provider.
- Shared disk reservations now cover concurrent jobs and archive preparation. Oversized tracks can offer lighter formats. Explicit MP3 128/320 output is verified with `ffprobe`; older unverified cache entries are bypassed. FLAC is 16-bit. Temporary session cleanup leaves unowned directories alone.
- Cache lookups verify format, quality and current track metadata. Stale fingerprint associations are rebuilt. History records the actual delivery and its cache key, not the original preview title. Failures retain a safe reason.
- Search and preview statuses now finish on error, cancellation, timeout or a full queue. Cancellation has priority over waiting work. Telegram multipart errors retain their API codes, retries respect `retry_after`, and a throttled retry keyboard can be restored once without repeating the download.
- SQLite delivery receipts let interrupted requests skip confirmed positions after restart. A confirmed direct `/msg` is recorded before replying to the administrator. An interruption between Telegram accepting a request and the local commit can still cause a duplicate.

### Privacy and administration

- Added persistent administrator roles, owner-only role changes, an audit log, `/perf`, redacted download traces, and text or copied notices via `/msg` and `/msgall`. Both notice paths recheck consent before every attempt, including retries. Users can opt out with `/notify off`.
- Personal history, Last.fm and sensitive administrative replies are private. `/id` still shows your own ID; `/id @username` now requires an administrator's private chat. Observed mappings expire after 30 days.
- Successful update acknowledgement removes the JSON payload and receipts. Deduplication metadata remains for seven days. Pending and isolated requests retain data for recovery. This is logical cleanup, not erasure of old backups or SQLite pages.
- Removed ban commands and enforcement. Legacy ban rows are not used or deleted. Removed the Octave Streaming integration and the inline placeholder setting `INLINE_PLACEHOLDER_FILE_ID`.

### Operations and recovery

- `/healthz` reports stalled polling, queue write failures and isolated unreadable updates. Bad rows no longer block later requests. Docker uses `/readyz` so an isolated row alone does not force rollback. Monitor `musicbot_updates_quarantined` and follow the [single-row recovery procedure](docs/deployment.md#isolated-telegram-updates).
- Added a pinned status message, bounded diagnostic history, expected-error digests, spike alerts, operator retry actions and cookie checks that verify both login and an actual media download. Cache hit ratio now uses confirmed track deliveries, not mixed request and track counts. New counters start at zero on upgrade.
- Deploy and rollback share a non-blocking lock per checkout. Deploy verifies the configured SQLite file and a WAL-aware backup before switching. Releases keep the previous image and verify recovery. Switching to an unlabelled image is blocked if outstanding delivery receipts could be replayed. See [rollback compatibility](docs/deployment.md#rolling-back-across-the-delivery-receipt-boundary).
- Startup, shutdown and health checks now have coordinated time budgets. The local Bot API and optional relay run under Compose profiles. `musicbot --version` reports the Git revision and date for deployment and archive builds.
- Go code moved under `src/`. GitHub Actions checks the release and stable Go toolchains, race detection, scripts, Compose and offline fixtures. Docker pins Go 1.26.5 and `yt-dlp` 2026.11.23. The per-user rate limiter no longer scans every active user on each request.

See the [completed 32-item audit](https://github.com/v0dol4zik/e6akl4k/issues/37), [notification consent follow-up](https://github.com/v0dol4zik/e6akl4k/issues/60) and [recovery changes](https://github.com/v0dol4zik/e6akl4k/pull/65). Thanks to @moloo4ni for the fixes, tests and review.

## [v2026.08.14] - 2026-08-14

### Added

- English project homepage with a linked Russian version.
- Project logo, hero artwork, status badges, and focused documentation pages.
- MIT license and automated GitLab Release creation for version tags.

### Changed

- Migrated the primary repository, CI pipeline, badges, and automated releases from GitHub to GitLab.
- Increased the default download concurrency to seven jobs without a waiting download queue.
- Restored lowercase Russian and English user-facing locale text.
- Updated CI images and split Go quality checks from the Docker build.

## [v2026.08.13] - 2026-08-13

### Added

- Hardened Docker deployment with backups, health verification, and automatic image rollback.
- SQLite-backed caching, pending update persistence, metrics, health checks, and administration commands.
- Inline search, metadata-link resolution, playlist ranges, archive splitting, and shared request deduplication.

### Security

- Added read-only cookies handling through isolated temporary copies.
- Added safe SSH hardening that disables password authentication only after validating an installed public key.
- Tightened container permissions and protected deployment secrets and backups.

[Unreleased]: https://github.com/v0dol4zik/e6akl4k/compare/v2026.12.14...main
[v2026.12.14]: https://github.com/v0dol4zik/e6akl4k/compare/v2026.08.14...v2026.12.14
[v2026.08.14]: https://gitlab.com/d6xd/e6akl4k/-/compare/v2026.08.13...v2026.08.14
[v2026.08.13]: https://gitlab.com/d6xd/e6akl4k/-/tags/v2026.08.13
