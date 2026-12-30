# Configuration

The bot reads `.env` from its working directory. Existing process environment variables take precedence over values from the file.

Copy the example before a manual launch:

```bash
cp .env.example .env
chmod 600 .env
```

## Telegram and paths

| Variable | Default | Description |
| --- | --- | --- |
| `BOT_TOKEN` | required | Token issued by `@BotFather`. |
| `CACHE_CHAT_ID` | empty | Private cache channel ID used for inline audio and, by default, for user-facing error reports. |
| `INLINE_CACHE_CHAT_ID` | empty | Legacy alias for `CACHE_CHAT_ID`. |
| `ERROR_REPORT_DM` | `spikes` | Administrator DM copies of individual error reports. Choose `spikes`, `all` or `off`. |
| `ERROR_CHAT_ID` | `CACHE_CHAT_ID` | Optional separate chat for user-facing error reports. Without both variables error reporting is disabled. |
| `LASTFM_API_KEY` | empty | [Last.fm API key](https://www.last.fm/api/account/create) for linking profiles and fetching lists. Removing the key hides `/lastfm` from the menu and help. Existing links remain in SQLite until the user runs `/lastfm off` or taps the unlink button in an old menu. |
| `SHAZAM_PYTHON` | `python3` (Docker: `/opt/shazam/bin/python`) | Python interpreter with `requirements-shazam.txt` installed for voice-message music recognition. No Shazam API key is needed. |
| `TELEGRAM_API_URL` | empty | Base URL of a local Telegram Bot API server, such as `http://telegram-bot-api:8081`. Empty means the cloud Bot API. See [Files over 50 MB](#files-over-50-mb). |
| `LOCAL_ZIP_CACHE` | `false` | Allow ZIP jobs to request a local Bot API copy of an exact cached YouTube ID, format and quality inside the existing download slot. Requires both `TELEGRAM_API_URL` and `TELEGRAM_FILE_DIR`. `getFile` may fetch a missing file into Bot API storage. A size or path mismatch falls back to the source. Never packs the original path. |
| `TELEGRAM_FILE_DIR` | empty (Docker: `/var/lib/telegram-bot-api`) | Read-only local Bot API working directory for voice recognition and tag editing. Absolute `getFile` paths are confined to this bot's token subdirectory. Native installations must share that directory with read access. |
| `YANDEX_SINGLE_PROXY` | empty | Optional override of `YANDEX_PROXY` for direct track links; albums and playlists keep the base route. |
| `YANDEX_FALLBACK_PROXY` | empty | Optional alternate proxy for single-track previews and downloads; tried once on a transient connection error, HTTP 451, or a slow primary transfer. |
| `YANDEX_PROXY` | empty | `socks5h://`, `socks5://`, `http://`, or `https://` proxy for Yandex Music requests, including single-track media downloads. See [Yandex Music outside the CIS](#yandex-music-outside-the-cis). |
| `VK_PROXY` | empty | Optional `socks5h://`, `socks5://`, `http://`, or `https://` proxy for VK Music and the signed-in VK Video / Clips retry. Public video requests do not use this proxy. A cached VK Music single-track media URL is tried directly without login cookies, then through `VK_PROXY` if slow or unsuccessful. A failed cached URL is refreshed through the regular authenticated route. Credentials are never logged. |
| `VK_SINGLE_SLEEP_MS` | `2000` | Delay between extraction requests for single VK tracks (500–2000 ms). Playlist pacing stays fixed at two seconds. |
| `YANDEX_COOKIES_FILE` | empty | Netscape-format Yandex Music cookies used only for Yandex Music links. The file must contain a valid `Session_id` cookie; the bot reads and isolates only Yandex domains. See [Yandex Music outside the CIS](#yandex-music-outside-the-cis). |
| `ADMIN_IDS` | empty | Comma-separated immutable owner IDs. Owners manage dynamic admins; all admins can use moderation, `/perf`, and redacted `/log`. |
| `DOWNLOAD_DIR` | `downloads` | Temporary download directory. |
| `DATABASE_PATH` | `$XDG_DATA_HOME/musicbot.db` | SQLite database path. Falls back under `DOWNLOAD_DIR` when `XDG_DATA_HOME` is unset. |
| `YTDLP_COOKIES_FILE` | `cookies.txt` | Netscape-format cookies file, read afresh for each isolated temporary copy. Replace it atomically; recreate the container after replacing a bind-mounted file. |
| `VK_COOKIES_FILE` | empty | Netscape-format VK session cookies for VK Music and direct VK videos or clips that require sign-in. Only cookies for VK origins enter the isolated temporary copy; other sites in the export are ignored. Empty makes the bot refuse VK Music links with an administrator message. In `docker-compose.yml` the file must exist as `./vk-cookies.txt` (an empty file still allows guest video downloads); see [deployment](deployment.md#vk-music-cookies). |
| `YTDLP_SLEEP_REQUESTS` | `0` | Delay in seconds between `yt-dlp` HTTP requests, from 0 to 60. |
| `YTDLP_CONCURRENT_FRAGMENTS` | `4` | Concurrent HLS/DASH fragments per `yt-dlp` process, from 1 to 16. |
| `YTDLP_YOUTUBE_CLIENTS` | `tv_simply` | First anonymous YouTube player clients, for example `tv_simply,web` or `default,-web`; failures try the `yt-dlp` defaults. Set `default` to start with the `yt-dlp` choice and retain `tv_simply` as fallback. The last successful set is tried first on subsequent downloads. See [deployment](deployment.md#http-error-403-forbidden-with-valid-cookies). |
| `YTDLP_YOUTUBE_COOKIE_CLIENTS` | `mweb` | Player clients for the download with cookies after YouTube asks to sign in. |
| `YTDLP_POT_PROVIDER_URL` | empty | Base address of a bgutil PO token server for YouTube, such as `http://bgutil-pot:4416`; empty runs `yt-dlp` without PO tokens. See [YouTube PO tokens](#youtube-po-tokens). |

## Scheduling and limits

| Variable | Default | Allowed range or meaning |
| --- | --- | --- |
| `DOWNLOAD_WORKERS` | `7` | Concurrent heavy downloads, from 1 to 32. |
| `DOWNLOAD_QUEUE_SIZE` | `0` | Waiting download slots. Zero rejects excess work immediately. |
| `BATCH_DOWNLOAD_WORKERS` | `3` | Concurrent tracks per collection, from 1 to 3, within `DOWNLOAD_WORKERS`. Set to `1` for sequential preparation. If one playlist can occupy every download slot, allow a small positive `DOWNLOAD_QUEUE_SIZE` so other users can wait. |
| `ALBUM_ZIP_CACHE` | `false` | Reuse a confirmed single ZIP document in the same private chat for up to 30 minutes (capped by `CACHE_TTL`). Independent of `LOCAL_ZIP_CACHE`; no local Bot API required. |
| `HISTORY_SEARCH` | `false` | Before a cold private text search, offer up to five exact YouTube matches from the sender’s last 50 download records with usable audio in cache and a button for full search. Warm search pages, groups, inline and recognition never consult history. |
| `SHORT_PLAYLIST_STREAM` | `false` | For selections of 3–10 tracks from unique YouTube snapshots or searched tracklists, send the first two positions before waiting for the rest. The default keeps a single album. ZIP, native lists and snapshots with repeated IDs keep the usual preparation. |
| `BATCH_STREAM_RESULTS` | `false` | Send fresh batch links as soon as their turn is ready, in input order. At most `BATCH_DOWNLOAD_WORKERS` tracks are in preparation or awaiting delivery. `false` preserves audio albums. ZIP and batches containing duplicate source aliases keep album preparation. |
| `YOUTUBE_MP3_STREAM` | `true` | Start the MP3 encoder (BEST, 128 or 320 kbps) during a single YouTube WebM/Opus transfer. At 128 and 320 kbps, direct HTTP(S) downloads with the image's urllib backend start at 1 KiB and adapt up to 16 KiB. Other backends keep 1 KiB. The bot verifies the requested bitrate. On failure, process the completed source locally. Set `false` for sequential processing. Other output formats and multi-item yt-dlp runs are unaffected. |
| `YOUTUBE_MP3_SPLIT` | `true` | For streaming YouTube MP3, pipe float PCM from a separate decoder when two CPUs are visible, this download holds the only active slot and neither downloads nor archives are waiting or otherwise active. Disable on constrained hosts. The bot checks CPU availability at admission and does not reserve a CPU. |
| `BUILD_FAST_LAME` | `0` | Docker build argument (`0` or `1`), not a runtime switch. On amd64, `1` builds a private LAME 3.100 with Clang 14. Requires rebuilding the image. No override for the system library, other formats or the normal file-based retry. |
| `YOUTUBE_SINGLE_EXTRACT` | `true` | With a chosen or saved format, defer a new single-video YouTube link's full extraction to the download. yt-dlp rejects live/unknown-duration/oversized media before transfer. A rejected item may need a metadata-only probe for lighter-format buttons. Text search, inline and recognized results use the same path when the video ID matches. Set `false` to restore the full preview path. |
| `LOOKUP_WORKERS` | `2` | Concurrent preview and search jobs, from 1 to 32. |
| `LOOKUP_QUEUE_SIZE` | `40` | Waiting lookup jobs. |
| `ARCHIVE_WORKERS` | `1` | Concurrent ZIP jobs, from 1 to 8. |
| `ARCHIVE_QUEUE_SIZE` | `10` | Waiting ZIP jobs. |
| `UPDATE_WORKERS` | `32` | Concurrent Telegram update handlers, from 1 to 256. |
| `UPDATE_QUEUE_SIZE` | `256` | In-memory update buffer. |
| `RATE_LIMIT` | `12` | Private-chat requests allowed per `RATE_WINDOW`. |
| `INLINE_RATE_LIMIT` | `60` | Inline requests allowed per `RATE_WINDOW`. |
| `RATE_WINDOW` | `1m` | Go duration used for rate limiting. |
| `MAX_PLAYLIST_TRACKS` | `200` | Maximum tracks one playlist request may select, from 1 to 1000. The range buttons still cover a longer playlist, and every selection downloads in batches of 10 tracks (individual files) or ZIP batches of about 700 MiB: 50 tracks in MP3 or M4A, 24 in FLAC. The limit also applies to Deezer and Yandex Music collections and pasted tracklists, whose tracks are searched on YouTube one by one. |
| `MAX_FILE_SIZE` | `52428800` | Maximum individual file size in bytes: up to 50 MiB on the cloud Bot API and up to 2000 MiB with `TELEGRAM_API_URL`. |

By default, seven downloads start immediately and there is no waiting download queue. An eighth simultaneous request receives a busy response. Lookup and archive jobs retain their own FIFO queues.

YouTube text searches share one lookup job per query before taking a queue slot. Case and whitespace differences are ignored; punctuation and version qualifiers are preserved. The bot keeps up to 512 successful result lists in memory for five minutes, keyed by a digest, not raw query text. It stores only video IDs, titles, artists and durations. Empty responses and errors are not cached. Each caller gets independent ranking, buttons and cancellation. The last cancellation stops the shared lookup. Direct links still go through their normal metadata and access checks.

For a single YouTube link without a saved format, `YOUTUBE_SINGLE_EXTRACT=true` first reads the title and author through oEmbed, with a three-second deadline and one global lookup slot. The format keyboard omits duration and size estimates on this path; yt-dlp checks duration/live status before transfer and the final file size before delivery. If oEmbed is unavailable, the existing full preview is used within the request's 45-second budget. Playlists retain their full preview. Saved-format and Telegram-cache hits still skip this metadata request.

**Optional encoder build.** Set `BUILD_FAST_LAME=1` in the Compose environment before building `music_bot` (or use `docker build --build-arg BUILD_FAST_LAME=1`). The extra stage downloads checksum-pinned source and needs an amd64 builder with Clang 14 from Bookworm; non-amd64 builds skip it. The compiler stays out of the runtime image. The library, archive, license and build script live under `/opt/musicbot-lame`. Only the streaming encoder changes its own library path. glibc selects the private library on CPUs supporting x86-64-v3 or higher and otherwise uses the system library. Rebuild with `0` to remove it. `YOUTUBE_MP3_STREAM=false` disables both encoder optimizations and the custom artwork path at runtime. No SQLite migration is needed.

Long individual playlists with unique YouTube IDs and searched tracklists send the first two positions together, then up to ten at a time. This works independently of `BATCH_STREAM_RESULTS`. Native playlists reuse one fresh listing per request within the export limit. VK Music keeps its own pacing.

An admitted collection releases its download slots between tracks and continues through a separate bounded FIFO queue, including with `DOWNLOAD_QUEUE_SIZE=0`. Two previews from one batch can run together, taking one global lookup slot each. Each full preview has up to 20 seconds within the batch's total 45-second budget. If a single YouTube video times out and `YOUTUBE_SINGLE_EXTRACT=true`, a bounded 10-second oEmbed fallback can provide its title and author. This fallback omits duration/size estimates; yt-dlp checks duration and live status before transfer after the format is chosen. Completed previews survive failures of other links. YouTube aliases share a canonical video ID, format, and quality for both the Telegram cache and concurrent source downloads. Cancelling one recipient leaves a shared source job alive until its last recipient leaves. An individual audio `file_id` alone is not a ZIP member. When the preview contains a YouTube snapshot, even a selection fitting in one ZIP batch uses the same bounded download workers and preserves the order and repetitions in the selected range. With `LOCAL_ZIP_CACHE=true`, an exact cached file can be copied from the local Bot API instead of downloading and encoding it again. Sending a ZIP does not populate the individual audio cache.

With `ALBUM_ZIP_CACHE=true`, a repeat request with a YouTube playlist snapshot can send a previously confirmed ZIP document by `file_id` after the normal preview and selection checks. The playlist ID, original range, ordered video IDs (including repeats), titles, artists, durations, format, quality and private recipient must match. A flat listing is not a fresh playback check. A generated YouTube Music album may be marked `unlisted` at the playlist level: it qualifies only when the YouTube tab extractor returns the same `OLAK5uy_…` album ID as the link. Ordinary unlisted playlists, private playlists, individually unlisted or restricted tracks, live entries and missing IDs or durations still rule out reuse. Partial, resumed, multi-batch or split archives and group chats are excluded. The bounded in-memory cache stores only the owner, a selection digest, the Telegram ID, size and expiry. It loses entries on history clear or restart. Expired entries cannot be served. No archive bytes, stream URLs or credentials are stored. A rejected file ID triggers a normal rebuild; ambiguous sends never trigger a second upload. `/perf last` reports ZIP file ID delivery separately from local copies, packing and uploads.

The bot fixes YouTube playlist positions at preview time using a bounded snapshot of public video IDs. Later edits to the playlist do not shift a selected range; unavailable positions fail individually. Old pending previews without a snapshot use the original playlist listing path. Searched tracklists overlap at most two searches/preparations through the global lookup/download gates and check the chosen candidate's cache before downloading. Disk space is estimated from known durations or an average track when duration is unavailable; final file sizes are still checked before delivery.

The zero request delay and four concurrent fragments favor download latency. Increase `YTDLP_SLEEP_REQUESTS` or reduce fragment concurrency if a source starts throttling the server IP.

When Telegram rejects the retry keyboard for a single-track cache request
(queue full or insufficient disk space) with `429` and a positive `retry_after`,
the bot waits at least that long without holding a download slot. It retries the
keyboard once, not the download. The wait is in memory only: cancelling, using
or evicting the choice, expiry and shutdown invalidate it. If the pause would
outlast the choice or Telegram rate-limits the retry again, no further message
is scheduled.

## Storage and operations

| Variable | Default | Description |
| --- | --- | --- |
| `CACHE_TTL` | `4320h` | Lifetime of cached Telegram `file_id` entries. |
| `DROP_PENDING_UPDATES` | `false` | Drop Telegram updates accumulated while offline. Enable only for an intentional one-time reset. |
| `SHUTDOWN_TIMEOUT` | `30s` | Maximum wait for handlers after cancellation. Compose reserves at least 10s for signal handling and cleanup (41s total by default). |
| `HTTP_ADDR` | `127.0.0.1:8080` | Health and metrics listen address. Docker overrides it to `0.0.0.0:8080`. |
| `LOG_FORMAT` | text | Set to `json` for structured logs. |
| `DISK_WARNING_BYTES` | `536870912` | Administrator warning threshold and target free-space floor for the [shared download budget](#download-disk-space). `/healthz` fails below a quarter of it. |
| `DISK_CHECK_INTERVAL` | `10m` | Administrator disk warning interval, separate from the download budget's sampling. |
| `STATUS_MESSAGE` | `true` | Keep a pinned status message in the error chat and announce failures and recoveries there. See [Status message](#status-message). |
| `COOKIE_CHECK_INTERVAL` | `3h` | How often to verify authentication and a full audio download with the configured cookies, signed-in player clients and PO provider. Runs independently of `STATUS_MESSAGE`. `0` disables scheduled checks, not manual or failure-triggered checks. In that case, successful results stay fresh for three hours. |
| `ERROR_DIGEST_INTERVAL` | `24h` | Window of the silent digest of expected errors. `0` disables the digest. |

Set `SHUTDOWN_TIMEOUT` in the project `.env` as a positive Go duration without surrounding whitespace (units `h`, `m`, `s`, `ms`, `us`/`µs`/`μs`, `ns`; fractions, compound values and a leading `+` are allowed). An exported override takes precedence; unset or empty effective values use `30s`. Compose passes this value to the bot and appends `11s` to the duration for Docker, since Compose truncates to whole seconds when creating the container. For example, `1m15s` gives `1m26s`, and `500ms` gives Docker 11 whole seconds. The bot rejects malformed, zero (including sub-nanosecond), negative and overflowing durations even if Compose accepts the combined string. The sum must also fit a Go duration or Compose rejects it. Recreate the container to apply changes. A longer grace period does not guarantee every download finishes. Interrupted updates still rely on the persistent queue and confirmed delivery receipts.

The local Bot API gets up to 30 connection attempts within 90s. Menu registration runs once alongside polling with a shared 30s deadline. The 240s healthcheck start period budgets 15s for local work (an estimate, not a filesystem or SQLite deadline), 30s for cloud logout, 90s for local connection, 30s for webhook deletion and 75s for the first poll. Docker ignores failures of probes started during this period while still starting; the first success marks the container healthy immediately. Recent Engines normally probe every 5s while starting, then wait 30s between probes. Deploy and rollback inspect immediately and after each 2s sleep through 280s (240s + 3s for a probe in progress + 30s interval + 3s next probe + 4s slack). Docker command execution time is additional; this is not a wall-clock deadline. Stopped or unhealthy containers fail immediately on inspection.

Completed tracks, user language, observed Telegram username-to-ID mappings, dismissed support notices, counters, pending Telegram updates, dynamic administrators, audit records, bounded performance samples, and 90 days of download history are stored in SQLite. Retention runs at startup and every ten minutes. It trims performance samples to the most recent 50,000 (at most 30 days). The post-download support notice is shown at most once per 24 hours until the user permanently hides it. IDs in `ADMIN_IDS` are immutable owners; only owners may use `/addadmin` and `/deladmin`.

Pending Telegram updates keep their JSON and any delivery receipts without an age limit so interrupted requests can resume. Confirmed positions are skipped on replay; an unknown Telegram outcome can still result in a repeat send. Setting `DROP_PENDING_UPDATES=true` explicitly discards pending updates and their receipts at startup. It does not remove [isolated updates](deployment.md#isolated-telegram-updates). A confirmed `/msg` is marked done with its audit entry before the administrator reply. An interruption before the local commit or loss of SQLite writes can still cause repeat delivery.

A successful acknowledgement atomically clears the update payload and removes its receipt. Only the update ID, `done` status, queue flags and timestamps remain. Once the row is more than seven days old (measured from completion), it is eligible for removal by the next retention run. Duplicate IDs are ignored until the row is removed. Startup recovery also clears older `done` payloads in batches without resetting that clock.

This is logical cleanup, not secure deletion. Historical data may remain in SQLite pages, WAL files, filesystem snapshots and existing backups. Deployment backups in `backups/` have no automatic expiry; operators must manage their retention and removal.

`/id` shows the sender’s own Telegram ID in any chat, without using the directory or spending a request. Only owners and administrators in their own private chat with the bot can use `/id @username`. Both hits and misses count against the caller's `RATE_LIMIT` / `RATE_WINDOW`. This is a local observation, not a live Telegram lookup: names can change or be reassigned. Mappings expire 30 days after the last observation, are excluded from lookups and report enrichment immediately on expiry, and are removed by the next retention run. Looking up a name does not refresh it.

The bot verifies MP3 128 and 320 with `ffprobe` before delivery. Older cache
entries for those two options are bypassed because their bitrate was not
verified. History is kept; on a cache miss, resend the original link to refill
the cache. Other cache options are unaffected. The old `inline-audio-cache.json`
is no longer imported because it contains only unverified MP3 320 file IDs.

Structured `media_stage` log records split latency into source probing/downloading, cover loading, transcoding, Telegram upload or remote fetch, and cached `file_id` delivery. Byte-carrying stages also report `size_bytes` and `bytes_per_second`. Samples are retained for 30 days with a 50,000-row cap and are available through `/perf [1h|24h|7d]`; `/log [fresh] <url>` returns a redacted trace of one real MP3 320 workflow.

In a private chat, admins can use `/perf last` after a download to see their own latest completed attempt since startup. The bounded in-memory association disappears on restart. SQLite groups stages by random trace ID and records the entry point, cache status when known, track count and duration band. The performance samples omit search text, user IDs and URLs. The recorder writes asynchronously, so the latest rows may take a moment to appear.

- `dispatch_queue` includes local persistence and waiting for an update worker. Measurement starts when the bot begins storing the update.
- `search_lookup` measures provider lookup and ranking. A warm search uses mode `search_cache` and appears as “cached search” in `/perf last`. This is independent of the Telegram audio cache and does not count as a delivered file cache hit. `search_results` measures elapsed time through Telegram accepting the result keyboard. Search attempts count yt-dlp invocations for that lookup, including shorter queries and a retry without cookies, not HTTP requests within yt-dlp. A shared lookup reports its count to each waiter; a warm hit reports zero.
- For one uncached attempt with a complete profile, HTTP counts and elapsed time cover calls to yt-dlp’s `urlopen` until return or error, not reading the response body. Repeated URLs need not have identical POST bodies. The process compares ephemeral hashes (up to 1,024 unique URLs); no URL, query, header, token or body is included in the profile. A late joiner or a retry does not inherit a partial profile.
- `choice_wait` sums intervals from accepted prompts to the arrival of their selection updates. It includes Telegram transit. `selection_to_delivery` runs from the last choice to first confirmed delivery.
- `request_first_delivery` and `request_total` include choice time. `first_delivery_processing` and `request_processing` exclude it. These milestones overlap. Source extraction, transfer and postprocessing already contribute to `source_download`.
- For a single YouTube download, `source_extract` ends at `before_dl`. Its parts are process startup through initialization of the bot's MP3 processor (`extract_startup`), provider extraction and normalization through `pre_process` (`extract_metadata`), filtering and format selection through `video` (`extract_selection`), and file setup including thumbnail retrieval (`extract_assets`). Without an MP3 processor the first two are combined as `extract_to_metadata`. These are elapsed intervals, not pure network or CPU time. Incomplete or ambiguous marker sequences and repeated extractions omit the breakdown in `/perf last`. Cover conversion happens later.
- The MP3 processor also reports `extract_http_open` (cumulative time to response headers), non-null yt-dlp cache reads / attempts, `extract_deno` (Deno calls) and `extract_pot` (PO token lookups, including possible cache hits). These are optional, potentially nested measurements, not additive or exclusive times. Missing timings are not proof that a service was unavailable. The PO token timing is not necessarily a network request to BGUtil.
- `/perf last` also reports the observed Deno provider call count and the longest call, including failed invocations before a valid profile is emitted. A call may include startup, library loading and execution; it is not necessarily a new process or a separate track. For collections only the count and maximum are shown, never the sum of overlapping durations. Counts stay in memory per selection. Missing or older profiles do not supply a count.
- For a single YouTube transfer, `transfer_setup` is the time before yt-dlp's internal download clock starts. `transfer_first_block` runs from that start to the first positive-byte progress report (not a packet-level time to first byte); `transfer_remaining` covers the rest of the internal clock. These intervals **divide** `source_transfer`, not extra time to add to it. Missing or inconsistent clocks suppress the affected details.
- On direct MP3-source HTTP downloads with one observed open before the first block, `transfer_headers` measures the time to open the response and `transfer_body` the interval between headers and the first positive progress event. They explain `transfer_first_block`, not extra time. Omit the breakdown for ambiguous opens, non-HTTP protocols or a mismatch of more than 25 ms against the downloader clock.
- Synchronous `cover_convert` belongs **inside** `transfer_setup`. An already downloaded WebP may instead be prepared in the background when a future availability time is known. `cover_async` overlaps the transfer and may finish later; do not add it to the total. `transfer_availability` is an estimate shown only if yt-dlp provided a future `available_at` and its implied delay matches setup after cover conversion within 100 ms. A long pause alone is not evidence of an availability delay. The bot does not change the provider's wait policy.
- `mp3_overlap` is the part of `source_transfer` during which the MP3 pipeline was also running. It is not extra time or a direct estimate of the saving. `source_postprocess` is the time left after transfer, including tags and cover art. Compare `selection_to_delivery` on similar uncached tracks.
- With the YouTube MP3 stream processor enabled, `mp3_finish` includes waiting for the worker and verifying the result. `audio_extract` measures file-based fallback using ExtractAudio for BEST or the fixed-bitrate processor for 128 and 320 kbps. `tags_cover` is a single copy-only mux for one JPEG and no chapters. Unsupported inputs or a failed mux use separate `audio_tags` and `cover_embed` processors without re-encoding a verified MP3. These are parts of `source_postprocess`. `mp3_encode` spans worker start through FFmpeg exit, **including** waits for input. Only a verified stream reports effective speed (track duration divided by that span). This is not a CPU benchmark.
- For playlist selections prepared in one ZIP batch, `zip_prepare` measures wall time for all tracks together, including queueing, local copies and source work. `/perf last` also shows the number of successful `zip_local_copy` operations, `zip_pack` time and Telegram upload time. A repeated ID may share one copy. These stages are not added to the overall elapsed time. Multiple batches may overlap, so their per-batch durations are not summed in this report.
- For a single completed YouTube file, `/perf last` also shows the source duration and recognized codec when known, downloaded bytes and the successful Telegram upload size when available. It omits per-file breakdowns for collections or multiple transfer attempts. Duration, codec and search count live only in the bounded last-request cache; they are not Prometheus labels.
- The inline clock starts at the selected query update. For a cached inline result Telegram's chosen-result feedback is the available delivery signal.

## Error reports

The operator feed goes to `ERROR_CHAT_ID` or, by default, the cache channel. Administrators now receive personal copies only for spikes. Set `ERROR_REPORT_DM=all` to restore all copies or `off` to disable copies. An explicitly configured private operator chat still gets the full feed. Use a group or channel for the feed to keep ordinary reports out of private messages. Disk and session alerts are independent of this setting.

The feed includes preview, search, download, playlist and ZIP delivery, cached re-send, `/history` and inline failures. A post contains the stage, the user ID and last known username, the link with only track-identifying query parameters (`v`, `list`, `t`, `track`), the search query, the format, and the error text with signed-URL and cookie fragments removed.

Cancellations, a busy queue, rate limits, and the playlist size limit are not reported. Identical stage and error pairs are folded for ten minutes (per-video IDs in `yt-dlp` messages are ignored for this comparison), and the next post of the same error shows how many repeats were folded since the previous report, even when the next post arrives hours later. A batch that failed only at the source uses the download stage. Per-track failures of one playlist or batch are combined into a single post. Posts are sent by one background worker at most every three seconds from a queue of 64 distinct reports; overflow is dropped and counted as `error_reports_dropped`, delivered posts as `error_reports_sent`.

Every report has a short ID such as `r1a2b3c4`, which is also written to the `error_report id=…` log line, and shows the bot commit and `yt-dlp` version. SQLite reports older than 14 days are eligible for removal during retention at startup and every ten minutes. The optional error digest also prunes them when due. This does not remove copies already sent to Telegram.

Errors caused by the content itself (a deleted, private, members-only, or geo-blocked video, an unsupported link, nothing found, HTTP 404 while fetching media) are expected: they are not posted one by one but summarised in a silent digest once per `ERROR_DIGEST_INTERVAL`, grouped by stage and error with the number of distinct users. `HTTP 404` and `HTTP Error 404` count as missing content only in media download, preview, batch preview, playlist and inline fetches. Delivery, service endpoints and unknown stages do not get this exception. An error that mentions a 403, a bot check, a rate limit, or "try again later" is always real, as is any error with a line that matches no expected pattern. Real errors are posted silently; when the same error reaches three different users within 15 minutes, a loud 🚨 spike post goes out even inside the folding window, at most once an hour per error. Administrators, for example one repeating a reported request, do not count as affected users.

Buttons under a report work for administrators only, and their answers go to the administrator's private chat:

- «повторить» repeats a link preview, download, playlist, batch, cached re-send, or inline request with the reported format, and the result comes to the administrator.
- «починено → пользователю» asks for confirmation, then tells the user the error was fixed and repeats the request for them. The report is claimed first, so two administrators cannot notify a user twice, and the action is recorded in the audit as `report_fix_sent`.
- «для разработчика» sends a plain-text copy for an issue: report ID, time, version, stage, source, redacted link, query, format, and error, without the user ID or username.

## Status message

With `STATUS_MESSAGE=true` the bot posts a status message to the error chat, pins it silently, and checks every minute:

- Telegram API (the local server when `TELEGRAM_API_URL` is set) with `getMe`;
- SQLite;
- free disk space: yellow below `DISK_WARNING_BYTES`, red below a quarter of it;
- YouTube cookies: authentication plus a full test audio download with cookies, and the age of the checked file. Green requires both checks to succeed for the current file within `COOKIE_CHECK_INTERVAL` (three hours when scheduled checks are disabled). A failed login is red; blocked media, inconclusive checks, missing results, changed files and expired successes are yellow;
- the Yandex relay, when `YANDEX_PROXY` is set, with a TCP connection to the proxy; the address is never shown;
- the YouTube PO token server, when `YTDLP_POT_PROVIDER_URL` is set, with a TCP connection to it;
- `yt-dlp`: the installed version and, once every six hours, the newest release on GitHub;
- error reports: yellow for an hour after the report queue dropped reports.

The message also shows real and expected errors of the last 24 hours, the last real error with its ID, the last spike, the download queue, the version, the uptime, and the update time. It is edited as soon as something changes and at least every ten minutes. When a component turns red, a loud 🔴 post goes out; a yellow component gets a silent 🟡 post and a recovery a silent 🟢 post with the duration of the problem (loud if the failure itself could not be posted). Component states and the message ID are kept in SQLite, so a restart neither repeats alerts nor posts a second message. If the message is deleted, the next edit posts and pins a new one.

The bot needs to post, edit, and pin messages in the error chat. In a channel that means the "post messages", "edit messages of others", and pin rights; if pinning fails, administrators get one private message about it.

Cookie checks share one gate across the schedule, failure detector and administrator check button. They use download capacity and a disk reservation, with a two-minute deadline and an 8 MiB audio limit; temporary cookies and audio are deleted. The check parses an authenticated private Watch Later response and downloads a fixed public test track without cache or anonymous retries. Playlist contents and signed media URLs are never logged or persisted. Results are stored atomically with a file SHA-256 and checker version: replacing cookies invalidates the result, and a new check starts within a minute when scheduling is enabled. Legacy login-only successes are rechecked on startup. A passing test confirms that track at that time; it does not guarantee that every YouTube video is accessible.

## Temporary sessions and database paths

Each bot process uses a private, locked `.musicbot-sessions-*` directory under `DOWNLOAD_DIR`. Startup reclaims only marked, unlocked directories. Old unmarked download directories must be reviewed manually. Keep persistent files outside that reserved namespace. `DATABASE_PATH` is a literal filesystem path, not a SQLite URI. If an older installation used `?`, `#` or percent escapes, verify and back up the actual database before upgrading: older versions could have opened a different file.

## Download disk space

Local media jobs share space on `DOWNLOAD_DIR`, including single tracks,
playlists, fragments, conversion files and ZIP output. The bot reserves an
estimated allowance before writing; an unknown duration starts with the
estimate for a four-minute track. For a single YouTube video the yt-dlp
`before_dl` hook updates the estimate using duration and source bytes as soon
as they are available. The bot requests the larger of twice the estimated
output and the sum of input and output. A refused increase stops the writer.
The log event `disk_refusal` records the reason, trace ID when available,
latest free space, floor, commitments, requested and observed bytes.
Administrators get one low-space notice and a recovery notice at 110% of
the configured floor. Failed filesystem checks preserve the alert state.

Legacy playlist parts can wait up to 15
minutes for space before taking a worker. Track-wise batches and playlists
look up cached Telegram file IDs first. Only the source flight that actually
writes needs a grant, even if several requests share it. A stale ID needs a
new grant before a fallback download; an ambiguous send failure does not
trigger a fallback. ZIPs still need local files.

Admission, growth and release use one lock. The bot subtracts outstanding
write commitments from filesystem free space. A live directory walk can
show pressure but cannot reduce a commitment. Credit is calculated afresh
only at a checkpoint: the writing process group has exited or the sole
in-process writer is synchronously paused, and the workspace cannot change
until credit is invalidated under the lock. Before another write, rewrite or
removal, the scope is marked mutable again. A slow subprocess can therefore
temporarily cause a safe request to wait or be refused. Read-only files need
no write allowance. The filesystem still charges them until reclaimed,
including hard links, open but unlinked files, and failed cleanup leftovers.

One sampler checks free space and tracked workspace metadata every 500 ms
while writers are active, with extra checks at write boundaries. It does not
read file contents or scan the download volume. The bot tries to grow an
underestimated writer's own grant first. When that cannot be done safely,
it stops that writer and its process group, not other recipients or jobs.
If space falls below the floor, it blocks new writes and may stop further
active writers. Work ready for read-only delivery can continue, and a disk
stop does not undo a confirmed delivery or count as user cancellation.

Each controlled media command reserves one of 64 lifecycle slots before
startup. Its sole owner checks the child without reaping it, signals the
group only with confirmed ownership, and calls `Wait` once. Cancellation or
observed leader exit/error starts a one-second request-side shutdown budget
for signaling, collection, pipe draining and group inspection. This does not
limit normal runtime or guarantee kernel termination. On timeout the owner
continues in the background. Callers abandon the command's output and stop
progress reporting; late writes are discarded. Controlled yt-dlp metadata
is limited to 8 MiB (private cookie checks retain their 1 MiB limit).

An unresolved command keeps its slot and full write commitment without
allocation credit, even after request completion and workspace removal.
After writer cleanup, a check runs after 500 ms. If still unresolved, later
budget activity can retry at most once per five seconds per group, without
overlapping a blocked check. Only confirmed collection or absence of the
child followed by a quiet group scan allows reclamation. Permanent kernel
or inspection failures can permanently reduce capacity; when all slots are
occupied new controlled commands are refused before startup.

This is best-effort protection, not a filesystem-enforced quota. A subprocess
can write past its allowance between checks. Free-space errors block new
writes; the floor is not an absolute guarantee.
Unrelated processes and the separate local Telegram Bot API server's files are
outside the bot's accounting. Small extractor and cookie setup files are not
tracked by workspace; if they share the filesystem, they still reduce its
reported free space. Bounded voice recognition scratch files use the system
temporary directory, not this download budget.

## Files over 50 MB

The cloud Bot API accepts bot uploads up to 50 MiB, about 7 minutes of FLAC, 20 minutes of MP3 320, or 50 minutes of MP3 128. FLAC is written as 16-bit, since sources are lossy and 24 bits only make the file larger. Before a download the bot skips a track whose estimated size exceeds `MAX_FILE_SIZE`; for FLAC, OGG, M4A, and MP3 best the estimate may exceed the limit by 25%, because their real size varies with the material, and the downloaded file is checked again before upload. A track over the limit is not an error: the user gets buttons with the formats whose estimate fits the limit, or one notice with such buttons for all tracks of a playlist or batch that did not fit. These cases are not posted to the error chat; they are counted as `downloads_too_large` and `downloads_too_large_<format>` and shown in `/stats`.

To send files up to 2000 MiB, run a local Telegram Bot API server. `docker-compose.yml` has an optional `telegram-bot-api` service (the `aiogram/telegram-bot-api` image in `--local` mode) that listens on port 8081 of the project network only:

1. Create an application at https://my.telegram.org/apps. An existing application, for example one of a Telegram client, works too.
2. Write its `api_id` and `api_hash` to `telegram-bot-api.env` as `TELEGRAM_API_ID=...` and `TELEGRAM_API_HASH=...`, then `chmod 600 telegram-bot-api.env`. The file is ignored by git.
3. Add `telegram-bot-api` to `COMPOSE_PROFILES` in `.env` (profiles are comma-separated, for example `COMPOSE_PROFILES=yandex-relay,telegram-bot-api`), set `TELEGRAM_API_URL=http://telegram-bot-api:8081` and a larger `MAX_FILE_SIZE` such as `524288000` (500 MiB), then redeploy.

On its first start with `TELEGRAM_API_URL`, the bot logs out of the cloud Bot API, as the local server requires, and remembers that in SQLite, so later restarts do not log out again. After the logout the cloud Bot API refuses the bot for 10 minutes: to move back, remove `TELEGRAM_API_URL` and the larger `MAX_FILE_SIZE`, wait 10 minutes, and redeploy. Until the local server answers, the bot retries for a minute and then exits, so Docker restarts it. Cached `file_id` values stay valid on both servers. The server's `/var/lib/telegram-bot-api` volume holds a directory per bot token; do not publish or list its contents. Compose mounts it read-only in the bot for voice recognition and grants the Bot API file group (101); the application confines reads to its own token directory.

## Yandex Music outside the CIS

Yandex Music answers HTTP 451 to servers outside the CIS: its links then get a "service refuses the server's country" message instead of a tracklist or a search. `YANDEX_PROXY` sends requests to `music.yandex.*` and `api.music.yandex.*` through a proxy with a CIS exit; other services and the Yandex artwork CDN are reached directly. The resolver timeout, redirect allowlist, and response limits stay the same.

`docker-compose.yml` has an optional `yandex-relay` service, an Xray client that exposes SOCKS on port 1080 of the project network only and forwards to a VLESS server in the CIS:

1. Copy `yandex-relay.example.json` to `yandex-relay.json` and fill in the `RELAY_*` placeholders, or replace the `relay` outbound with the one from your VLESS client config (keep the `relay` tag). The file is ignored by git.
2. `chown 10001:10001 yandex-relay.json && chmod 0600 yandex-relay.json`.
3. Append `COMPOSE_PROFILES=yandex-relay` and `YANDEX_PROXY=socks5h://yandex-relay:1080` to `.env`, then redeploy.

The relay routes only Yandex Music host names and drops every other destination, so it cannot be used as a general exit. Use `socks5h` so that the host name, not a local DNS answer, reaches the relay.

### Single-track preview retries

With a distinct `YANDEX_FALLBACK_PROXY`, a single-track probe has up to
10 seconds on the primary route and 18 seconds on the alternate. A transport
failure on the alternate allows one new connection to the primary for up
to 10 seconds. The request deadline always applies. The stages
`yandex_probe_primary`, `yandex_probe_fallback` and `yandex_probe_reconnect`
record the outcome without proxy addresses.

## YouTube PO tokens

A DNS error, unreachable route, connection reset or timeout on the first
anonymous download permits one fresh extraction with internal retries
disabled and a 10-second socket timeout. Only an unreachable route selects
IPv4 for that attempt. Reconnects require at least five seconds remaining
when the request has a deadline. The bot retries only missing positions.

When both anonymous clients return a media download 403, the bot can make
one final attempt using an isolated copy of the configured session. This
requires a PO provider, YouTube cookies and enough time left to retry.
The same rule applies if YouTube first explicitly asks the client to sign in
to confirm it is not a bot and the second client gets a media 403 for the
same video. This mixed case is limited to single-video jobs (including
individual playlist workers), not multi-item yt-dlp runs. Explicit sign-in
requests on the last anonymous attempt still use the existing cookie path.
Retry stages include elapsed time and actual success.

YouTube answers media requests without a proof-of-origin (PO) token with `403` for more and more clients, and which clients still work without one changes from hour to hour (see [deployment](deployment.md#http-error-403-forbidden-with-valid-cookies)). `docker-compose.yml` has an optional `bgutil-pot` service, the [bgutil PO token server](https://github.com/Brainicism/bgutil-ytdlp-pot-provider), which listens on port 4416 of the project network only. The bot image ships the matching `yt-dlp` plugin in `/opt/yt-dlp-plugins`, outside the default plugin folders, so it loads only when the provider is set:

1. Add `bgutil-pot` to `COMPOSE_PROFILES` in `.env` (for example `COMPOSE_PROFILES=yandex-relay,telegram-bot-api,bgutil-pot`; a later line overrides an earlier one) and append `YTDLP_POT_PROVIDER_URL=http://bgutil-pot:4416`.
2. Redeploy. Every `yt-dlp` call then gets `--plugin-dirs /opt/yt-dlp-plugins --extractor-args youtubepot-bgutilhttp:base_url=http://bgutil-pot:4416`, and the status message gets a "токены YouTube (PO)" line ("YouTube PO tokens" in English).

The server sends YouTube's challenge to YouTube from its own container and never sees the cookies. A token takes a few seconds on the first request and is cached by the server afterwards. With tokens, on 2026-09-26 the anonymous `tv_simply`, `mweb`, and default clients and the signed-in `mweb` client downloaded fully, while the default signed-in clients still got `403`, so the default `YTDLP_YOUTUBE_CLIENTS` and `YTDLP_YOUTUBE_COOKIE_CLIENTS` stay right.

The plugin refuses a server of another version: bump the `bgutil-pot` image in `docker-compose.yml` and `BGUTIL_PLUGIN_VERSION` with `BGUTIL_PLUGIN_SHA256` in the `Dockerfile` together. Both are third-party code, pinned by digest and checksum; review a release before bumping it. To turn the provider off, remove `YTDLP_POT_PROVIDER_URL` and redeploy.

## Notices

Administrators post notices with `/msgall <text>` to every user the bot knows and `/msg <tg_id> <text>` to one user. Instead of text, either command can reply to any message (text, photo, video, or file), which is then copied as is. Formatting of the text is kept. `/msgall` first shows the notice exactly as users will get it and sends it only after the author confirms; confirmation expires after 15 minutes and is lost on restart, so a notice is never sent twice. Broadcasts run one at a time in the background at 20 messages a second, and the confirmation message shows progress and a final report of delivered, unreachable (blocked the bot or deleted the account), and failed recipients. Broadcasts skip the sender.

Both `/msgall` and `/msg` check the recipient’s current notification setting before every text or copy attempt, including retries after a Telegram rate limit. A missing profile or muted notifications mean no delivery. A failed check also stops delivery; checking never creates a profile. Opting out cannot recall a request already submitted to Telegram. `/msg` reports details only in the administrator’s private chat. The audit records confirmed `/msg` deliveries and the start of each confirmed broadcast.

Every notice carries a button that mutes further notices; users can also switch them with `/notify`, `/notify on`, and `/notify off`. The setting is stored in SQLite.

## Track tags

In a private chat, reply to an audio message or a supported document with `/edit New title`. Alternatively, send `/edit` and reply to the prompts. The three lines are title, artist and album. Use `-` to skip a field. Each field accepts up to 200 characters. Only the latest prompt per user is active and expires after 15 minutes or a restart.

The Docker image already provides Mutagen. For native installations, make sure `python3 -I -c "import mutagen"` works in the bot environment. Editing uses a private temporary copy and the normal download worker and disk limits. The cloud download limit for the editor is 20 MiB. Local Bot API deployments use the configured file limit. Edited copies bypass the shared track cache.

## Music recognition

Send a private voice message with 5–20 seconds of music playing. The bot accepts recordings of 3–60 seconds up to 2 MiB, identifies the artist and title through Shazam, and searches YouTube for the full song. A confident match is sent automatically as MP3 320 regardless of `/settings`; uncertain versions get selection buttons that also download MP3 320. Speech, silence, or a song outside Shazam's catalog may not produce a match. Forwarded audio files still use their tags for title search.

The Docker image includes a separate Python 3.11 environment with `shazamio` 0.9.0. For a native installation, use Python 3.10–3.15 and `ffmpeg`; the current ShazamIO core decodes the normalized 12-second sample itself.

```bash
python3.11 -m venv /path/to/shazam-venv
/path/to/shazam-venv/bin/python -m pip install -r requirements-shazam.txt
```

Set `SHAZAM_PYTHON=/path/to/shazam-venv/bin/python` in `.env`. Missing recognition dependencies produce a localized unavailable message; text searches and downloads continue to work.

The cloud sample is downloaded only from the configured Telegram server with a byte limit and no redirects. A local Bot API returns an absolute file path instead: Compose shares its working directory read-only, and the bot accepts only regular files inside its own token directory, with the same byte limit and protection against escaping symlinks. For a native local Bot API, set `TELEGRAM_FILE_DIR` to its working directory and grant the bot read access (the Compose image uses group 101). `ffmpeg` decodes at most 60 seconds locally to mono 16 kHz PCM; `shazamio` sends the resulting fingerprint to Shazam. Temporary recordings and WAV files are removed after recognition, including on errors. Recognition shares the bounded lookup queue and holds the per-user heavy-job slot through automatic MP3 delivery. One Python process and one Shazam client serve only this voice message. Go requests up to three windows, stopping after two matching votes, and retries a normalized sample only on a complete miss. The recognizer has a 65-second deadline; each window allows 12 seconds and at most two provider HTTP attempts. Recordings and recognition fingerprints are not persisted or included in error reports.

## Newgrounds audio

Send `https://www.newgrounds.com/audio/listen/<id>` for a public track. The bot downloads the original Newgrounds audio through the usual format, size-limit, cache, and inline workflows. Text searches still query YouTube. User pages, collections, games, and movies are not accepted as Newgrounds audio links.

The binary embeds a small `yt-dlp` audio extractor for the current page layout. It is loaded only for Newgrounds in a private temporary plugin directory, removed after the process. An HTTP 403 with the NG Guard page gets one browser-proof attempt and one download retry, using an isolated temporary cookie file. No remote JavaScript is executed. Only fixed HTTPS Newgrounds endpoints are contacted; redirects are rejected and responses are limited to 64 KiB. The handshake takes at most 25 seconds and proof computation at most 10 seconds. SHA-256 and Argon2id proofs have difficulty and attempt limits; Argon2id is capped at 16 MiB, two iterations, and two lanes. No new environment variables or account credentials are required for public tracks.

## Inline mode

1. Create a private Telegram channel.
2. Add the bot as an administrator with permission to post messages.
3. Set its numeric ID as `CACHE_CHAT_ID`.
4. Run `/setinline` in `@BotFather` and configure a placeholder such as `Find music`.
5. Run `/setinlinefeedback` and set it to `100`. Without inline feedback, Telegram does not tell the bot which result was sent, so a track that is not cached yet stays a loading message.
6. Restart the bot and type `@username song name` in any chat.

Inline results show the track title, artist, duration, and YouTube thumbnail. A track already in the cache channel is sent as audio right away; any other track is sent as a loading message with a cancel button, and the bot turns that message into the audio once the MP3 320 is downloaded and cached. A pasted YouTube, SoundCloud, Newgrounds, or other supported link becomes one result, and a music-service track link is searched on YouTube by its title. Playlists and albums are left to the bot chat, and the button above the results says why the list is empty.
