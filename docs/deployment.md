# Deployment

## One-time bootstrap

The supported deployment target is a Debian or Ubuntu server with root or
`sudo` access.

```bash
chmod +x bootstrap.sh deploy.sh rollback.sh
./bootstrap.sh
```

The bootstrap script:

- Installs Docker Engine and Docker Compose when needed.
- Creates `.env` with `BOT_TOKEN` if it does not exist.
- Creates the persistent `downloads/` and `cache/` directories.
- Creates any missing `cookies.txt`, `vk-cookies.txt`, and `yandex-cookies.txt`
  next to `docker-compose.yml`.

New cookie files are owned by `10001:10001` with mode `0600`. Existing cookie
files are left unchanged and must already be readable by the bot. Compose
mounts all three files read-only, even if a provider is unused. The VK and
Yandex files can be empty until you need them.

For a non-interactive bootstrap, provide the token and optionally a YouTube
cookie export. `COOKIES_FILE` is used only if `cookies.txt` does not exist:

```bash
BOT_TOKEN='123456:...' COOKIES_FILE='/tmp/cookies.txt' ./bootstrap.sh
```

Run bootstrap for initial host provisioning, or rerun it to create missing
cookie files on an existing installation. `deploy.sh` checks that the required
files and directories exist before building or pulling an image. Deployments
never modify `.env` or cookies.

## Optional key-only SSH authentication

Bootstrap leaves SSH authentication settings and the SSH service alone. It
also disables APT's `needrestart` hook for its package installs.

Configure key-only SSH separately if you want it. Keep your current session
open and verify a successful key-based login in a separate session before
disabling password or keyboard-interactive authentication. Do not count a
login that fell back to a password. Keep the original session open until a
new key-based login succeeds after the change.

## Updating an installation

If the server contains a Git checkout:

```bash
git pull --ff-only origin main
./deploy.sh
```

If files are uploaded through SFTP, upload the updated tracked files without
overwriting `.env`, `cookies.txt`, `vk-cookies.txt`, `yandex-cookies.txt`,
`cache/`, `downloads/`, or `backups/`, then run:

```bash
cd /path/to/e6akl4k
./deploy.sh
```

Without an argument, `deploy.sh` gives each local build a fresh tag, even for
repeated builds of the same commit. In a Git checkout, the tag includes the
revision and marks staged, unstaged, and non-ignored untracked changes as dirty.
The local build embeds this same revision (including `-dirty`) and the commit
date in the binary. Status and error reports display them, for example
`123456789abc-dirty (2026-03-19)`. Run `musicbot --version` to inspect the
binary without starting the bot or loading `.env`. The unique suffix of the
image tag is not part of the revision.

`git archive` supplies its own short revision and date. A plain source copy
without metadata reports `dev`. For a manual `docker build` from a checkout,
pass both `--build-arg BUILD_COMMIT=<hash>[-dirty]` and
`--build-arg BUILD_DATE=YYYY-MM-DD`; `.git` stays outside the build context.

To deploy a prebuilt image, pass its exact tag:

```bash
./deploy.sh registry.example.com/group/project:0123456789abcdef
```

Before building or pulling, the script keeps a local tag for the image ID of
the healthy running bot, or uses the last recorded healthy image if no healthy
bot is running. It validates Compose, free space, and SQLite, creates a
timestamped database backup, and starts the new image. The database path is
resolved from the Compose configuration. Keep a custom `DATABASE_PATH` inside
`/app/cache` or `/app/downloads` so `deploy.sh` can back it up on the host. A
further deployment on an older installation may require `jq`; install it with
`sudo apt-get install jq` or rerun `bootstrap.sh`.

`deploy.sh` uses the resolved `music_bot` environment and the standard
`cache/` and `downloads/` bind mounts. Relative database paths start at `/app`.
Use a literal path without symlinks or control characters. The script checks
image defaults, the rendered Compose configuration and the environment and
mounts of an existing container (even a stopped one). Different database paths,
nonstandard bind sources, overlapping mounts and inspection failures stop
deployment. Image state does not
record database paths, so after container removal the script cannot identify a
previous path. Verify the configured file and back up your data before changing
paths. Deployment never selects a replacement database or migrates files.

A missing database is allowed only when there is no bot container, no saved
release history, and no files or links under `cache/`, `downloads/` or
`backups/`. Otherwise check the mounts and configuration before retrying.

For an existing database, deployment runs `quick_check` and uses SQLite's
online `.backup` to include committed WAL data. It requires `integrity_check`
to return exactly `ok` and checks that the copy contains a non-internal
table. This rejects empty snapshots, not unrelated databases with valid tables. Only then
does it publish `backups/musicbot-<UTC timestamp>.db` (mode `0600`) by hard
link in the same directory. Backup errors, including a name collision, stop
deployment before any container switch. Existing backups are not overwritten
or pruned. Publication is atomic, not a guarantee of durability after power
loss. To test recovery, copy a backup into an isolated empty directory,
open the copy with SQLite, run `PRAGMA integrity_check` and verify expected
records. Never test a restore over the live database.

If startup fails, the container stops or becomes unhealthy, or the health
check times out, the script tries the previous image. It reports recovery only
when that container is healthy. The deployment still exits nonzero, even if
recovery succeeds. On a first deployment there may be no image to restore.

### SQLite schema upgrades

Keep a verified pre-upgrade backup before starting a new image. The bot reads
`PRAGMA user_version` at startup. Version 0 covers new and pre-versioning
installations, including partially applied legacy column additions. Step 1
imports that schema; step 2 indexes the expiry time of observed Telegram names.
Step 3 adds the local receipt time for updates and anonymous request fields to
media stage samples. Keep a version 3 compatible rollback image when upgrading.
Pending steps, version changes and legacy cache repair markers commit in one
transaction. A failed upgrade rolls back; fix the reported cause before retrying.
The bot rejects unsupported schema versions. Do not edit `user_version` by hand.
Image rollback does not roll back SQLite: check schema compatibility before
starting an older image and test any required restore on a separate copy.

### Rolling back

`deploy.sh` and `rollback.sh` share a non-blocking `flock` (from `util-linux`)
on the project directory. A concurrent invocation in the same checkout exits
with status `75` before reading release state or calling Docker. Retry after
the first operation finishes, including any automatic recovery. No lock file
needs to be removed after a failure. This does not coordinate separate checkouts
or direct `docker compose` commands.

To restore the saved previous image, run as the normal deployment user with
`sudo` access:

```bash
./rollback.sh
```

If the previous image is missing or the saved state is invalid, `rollback.sh`
reports the problem without starting a container. Only a healthy deployment or
manual rollback replaces `.deploy/images`. The first line is the current image,
and the second is the previous image if there is one. Failed releases and
automatic recovery leave the file unchanged. The scripts read the old
`.deploy/current-image` and `.deploy/previous-image` files until the first
successful operation writes the new file. On a failed manual rollback the script
tries to restore the image that was healthy before the rollback and still
returns a nonzero exit status.

Both images are retained under local `musicbot:retained-*` tags so a build
cannot overwrite them. `sudo docker image prune` without `-a` only removes
dangling images. Do not remove either saved tag or use `docker image prune -a`
or `docker system prune -a`; those commands can remove an inactive rollback
image. Image rollback does not revert configuration or restore a database
backup.

### Rolling back across the delivery receipt boundary

A pre-receipt bot (e.g. `cd31e42`) can resend a track already delivered by a
newer bot. A database backup does not undo a delivery on Telegram. **Use the
current deployment scripts even when targeting an old image.** A direct
`docker compose up` or old copy of the scripts bypasses these checks.

`deploy.sh` and `rollback.sh` check the target image for the Docker label
`io.github.e6akl4k.delivery-receipts=1`, including during automatic recovery.
Treat an unlabelled image as incompatible even if it happens to support receipts.
For such an image the scripts check SQLite read-only before switching. If the
service is running, they stop it and check again to catch a receipt written
during shutdown. On a failed second check they attempt to restart the intact
container. The check assumes a single writer instance managed by these scripts.

Before a downgrade, use the actual `DATABASE_PATH` (including any override).
On databases with a `delivery_receipts` table the following must return zero:

```sql
SELECT count(*) FROM delivery_receipts r JOIN telegram_updates u USING(update_id)
WHERE u.status != 'done';
```

A failed query or an outstanding receipt, including one in quarantine, prevents
starting an incompatible image. If automatic recovery is blocked, the failed
release may still be unhealthy. Inspect `docker compose ps` and logs. Recover
using a known-good **compatible** build with `DROP_PENDING_UPDATES=false`,
review quarantined rows below, allow deliveries to finish and retry. Never
remove receipts or reset the queue just to bypass this check.

### Switching to a local Telegram Bot API server

Images older than `TELEGRAM_API_URL` support refuse to start with `MAX_FILE_SIZE` above 50 MiB and would talk to the cloud Bot API, which refuses the bot for 10 minutes after the switch. Switch in two deployments, so that an automatic rollback never lands on such an image:

1. Deploy the new code with the unchanged `.env` and check that the bot is healthy.
2. Create `telegram-bot-api.env` (see [Files over 50 MB](configuration.md#files-over-50-mb)),
   back up `.env`, add `telegram-bot-api` to `COMPOSE_PROFILES`, set
   `TELEGRAM_API_URL=http://telegram-bot-api:8081` and the larger `MAX_FILE_SIZE`,
   then run `./deploy.sh "$(sudo head -n 1 .deploy/images)"`. The bot log should
   show logout from the cloud API and a connection to `http://telegram-bot-api:8081`.

To move back, restore the previous `.env`, redeploy the current image 10 minutes after the switch at the earliest, and stop the server with `docker compose stop telegram-bot-api`. Roll back to an image without local server support only after that.

## YouTube cookies

YouTube may respond with `Sign in to confirm you're not a bot` on a VPS. Export cookies from a signed-in account in Netscape format and deploy them with:

```bash
sudo install -o 10001 -g 10001 -m 0600 "$HOME/cookies.txt" ./cookies.txt
./deploy.sh
```

The source file is stored with `0600` permissions and mounted read-only. Every `yt-dlp` operation uses an isolated temporary copy, so concurrent processes cannot corrupt the original file.

If the bot check returns, replace the mounted file explicitly and run the deployment again. `deploy.sh` itself never overwrites it.

### `HTTP Error 403: Forbidden` with valid cookies

Without a PO token provider, YouTube binds a signed-in cookie session to SABR-only streaming or to PO-token-bound media URLs. The metadata probe still succeeds, but every media request returns `403` whichever client `yt-dlp` picks, while the same download without cookies works. So YouTube downloads start without cookies, and only the tracks that failed are downloaded again, so a playlist never starts over. A server IP that YouTube has flagged also gets `HTTP Error 429` and "Sign in to confirm you're not a bot" on the web clients without cookies, and which clients still work changes from hour to hour. On 2026-09-26 (`yt-dlp` 2026.08.19), while the IP was flagged, the anonymous `tv_simply` client and the signed-in `mweb` client downloaded fully, while `android_vr` and the default signed-in `tv_downgraded` got `403` on the media URL. A few hours later `tv_simply` offered no formats without a GVS PO token, and the anonymous default clients worked again. So the download without cookies alternates between `YTDLP_YOUTUBE_CLIENTS` (`tv_simply`) and the `yt-dlp` default clients, and starts with the set that got the last download through; the choice resets to `YTDLP_YOUTUBE_CLIENTS` on restart. A `403`, a bot check, no audio format, or "The page needs to be reloaded" from the first set gets one more attempt without cookies with the other set, logged as `youtube_forbidden_retry` with the `clients` it used. The final signed-in attempt uses the configured cookies and `YTDLP_YOUTUBE_COOKIE_CLIENTS` (`mweb` by default) and is logged as `youtube_signin_retry`. It applies to explicit sign-in requests and, with a PO provider and enough time remaining, [specific media 403 sequences](configuration.md#youtube-po-tokens). Probes and searches still send the cookies first; one that fails with `403` is retried once without cookies, logged as `cookie_forbidden_retry` and counted in `youtube_cookie_retries`.

Setting `YTDLP_YOUTUBE_CLIENTS=default` starts with yt-dlp's standard clients and uses `tv_simply` for the second anonymous attempt. Both client choices and the signed-in fallback remain available. Compare full downloads on the server before changing the preference: fragment concurrency affects HLS/DASH, while a selected HTTPS audio stream may see no improvement from additional fragment workers.

YouTube also sends an occasional `403` to cookies that still work, so a suspicion alone never alerts. When three retries happen within ten minutes, or a download fails with a bot check or rotated cookies, the bot verifies a private authenticated Watch Later response (`:ytwatchlater`) and then fully downloads a fixed public audio track with the same isolated cookies. The media probe uses `YTDLP_YOUTUBE_COOKIE_CLIENTS` and the configured PO provider, with no anonymous fallback or cache. Administrators get a replacement alert only for an explicit authentication failure; working login with blocked media is yellow, while network, rate-limit and provider failures remain inconclusive. A successful full check is trusted for 30 minutes for suspected failures. Detector results are counted in `youtube_cookie_login_ok`, `youtube_cookie_login_failed`, `youtube_cookie_login_degraded`, and `youtube_cookie_login_unknown`. Alerts are sent at most once every six hours. The check button repeats this strict check and records its result for the status message.

The same full check runs every `COOKIE_CHECK_INTERVAL` (three hours by default), even when the status message is disabled. Green means that authentication and the test download both succeeded recently for the exact current file. A result is stored atomically with its file hash and checker version. Missing checks, replaced cookies and expired successes are yellow; the first startup check runs immediately for old login-only results, changed files and overdue checks. File replacement is detected within a minute. Checks share one gate and existing download/disk limits, with a two-minute deadline and an 8 MiB media limit, and remove all temporary files.

To confirm the diagnosis manually, run the same download inside the container with and without `--cookies`:

```bash
sudo docker exec e6akl4k-music_bot-1 sh -c 'cp /app/cookies.txt /tmp/c.txt && yt-dlp --ignore-config --cookies /tmp/c.txt -f bestaudio -o /tmp/t.%(ext)s <url>; rm -f /tmp/c.txt /tmp/t.*'
sudo docker exec e6akl4k-music_bot-1 sh -c 'yt-dlp --ignore-config -f bestaudio -o /tmp/t.%(ext)s <url>; rm -f /tmp/t.*'
```

If only the first command fails with `403` while Watch Later passes, authentication works but downloading with that session does not. The bot can still serve public tracks anonymously; cookie status must stay yellow until the signed-in test download also succeeds. Replacing cookies is appropriate for rejected authentication; a media-only failure may instead require a different signed-in client or a working PO token provider. One passing public track does not guarantee access to every video.

When YouTube changes which clients work, compare them with the same command and `--extractor-args youtube:player_client=<client>` (with and without `--cookies`), then set the clients that download fully in `.env` without rebuilding the image. `--test` is not enough: it fetches only the first 10 KiB, which often succeeds where the full download gets `403`. The longer-term fix is a PO token provider: the optional `bgutil-pot` service runs third-party code next to the bot, so it is off by default; see [YouTube PO tokens](configuration.md#youtube-po-tokens). With `YTDLP_POT_PROVIDER_URL` set, add `--plugin-dirs /opt/yt-dlp-plugins --extractor-args youtubepot-bgutilhttp:base_url=http://bgutil-pot:4416 -v` to the commands above; the verbose log then lists `bgutil:http` among the PO token providers.

## VK Music cookies

VK Music returns full tracks only to a signed-in session. Export cookies from a browser where music plays on `vk.ru` in Netscape format and deploy them as the VK cookies file:

```bash
sudo install -o 10001 -g 10001 -m 0600 "$HOME/vk-cookies.txt" ./vk-cookies.txt
./deploy.sh
```

The file must exist next to `docker-compose.yml`; an empty `vk-cookies.txt` disables VK Music links, and the bot answers them with a message that the administrator needs to connect a VK session. Only cookies for VK origins are used, even if the export contains other sites; each `yt-dlp` operation works with an isolated temporary copy. VK issues the session cookie (`remixsts`) with a short client-side lifetime, so the browser export date can already be in the past — the server keeps accepting it while the server-side session is alive. The session is also bound to the login IP region: export it from a browser whose traffic exits through the same network as the bot, for example an SSH SOCKS tunnel through the server (`ssh -D 1080 -N <server>` with a separate browser profile). When the bot starts reporting that a VK session is required, export fresh cookies and replace the mounted file; `deploy.sh` never overwrites it.

### VK Video and Clips

Direct `/clip<owner>_<id>` and `/video<owner>_<id>` links on `vk.ru`, `vk.com` and `vkvideo.ru` use the guest extractor first. When VK explicitly requires sign-in, the bot retries using the VK Music session and optional `VK_PROXY`. No extra cookie file is needed. Use a dedicated account. The retry passes only the numeric video identity to `video.get`, not share keys, and requires VK to permit both download to device and reposting. Private, live, DRM-only and unsupported videos do not get an authenticated audio download.

For sign-in-only links, inline mode shows a temporary result by ID. Selecting it triggers the full access check before any cached audio can be sent. A missing or invalid session is reported separately from a private or deleted video.

## Operations

```bash
sudo docker compose ps
sudo docker compose logs -f
sudo docker compose restart
sudo docker compose down
```

The HTTP server listens on `0.0.0.0:8080` inside the container, but Compose does not publish it externally:

```text
GET /healthz   Telegram polling (`telegram_polling`), SQLite, yt-dlp, cookies (`yt_dlp_cookies`: ok/failed/unknown; no green for stale or unverified results), disk, and queue state as JSON
GET /readyz    Docker readiness; isolated updates alone do not trigger rollback
GET /metrics   Prometheus metrics
```

Use an authenticated reverse proxy or a local-only port binding before exposing any endpoint.

### Status message

With `STATUS_MESSAGE=true` (the default) the bot keeps a pinned status message in the error chat (`ERROR_CHAT_ID`, or the cache channel): Telegram API, SQLite, disk, cookies, the Yandex relay, the `yt-dlp` version, error counts, and the queue. Make the bot an administrator of that chat with the rights to post, edit, and pin messages. If it cannot pin, the message is still posted and edited, and administrators get one private message about the missing right. The message ID is stored in SQLite, so deployments edit the same message; after it is deleted, the next edit (on the next change, or within ten minutes) posts and pins a new one.

### Prometheus scrape

`/metrics` exports persistent counters (`musicbot_counter_total{name}`), per-stage latency quantiles and success ratios for the last hour (`musicbot_stage_seconds{stage,source,quantile}`, `musicbot_stage_ok_ratio{stage,source}`), and the Telegram cache hit ratio (`musicbot_cache_hit_ratio`). SQLite aggregates are cached for 30 seconds except for the live quarantine count:

```yaml
scrape_configs:
  - job_name: musicbot
    scrape_interval: 30s
    metrics_path: /metrics
    static_configs:
      - targets: ["127.0.0.1:8080"]
```

`musicbot_cache_hit_ratio` is `delivered_tracks_cached / delivered_tracks` (zero before the first delivery). Both SQLite counters start with the first confirmed delivery after upgrading to track-based accounting. `/stats` and `/perf` show the same cumulative counts; the `/perf` time window applies to stage samples, not this ratio. Legacy `cache_hits` (`musicbot_cache_hits_total`) and `downloads_*` remain available but mix cache events and request outcomes, so they are not backfilled into the new sample.

Count each delivered track position, including repeats and history replays. Audio and document sends require a positive message ID and the corresponding media file ID. Albums count distinct confirmed audio messages up to the number submitted. Each confirmed ZIP document counts the audio positions actually packed into that part as fresh deliveries, not the requested length or the number of archive entries. Failed, skipped and non-audio entries do not count.

Only existing cached results count as hits. Uploading to the cache channel is preparation, not delivery. All recipients sharing a fresh preparation count as fresh on successful delivery, even when Telegram sends by `file_id`. A preparation that finds an existing entry, or a later independent cache lookup, counts as a hit on delivery.

Inline previews never count. Ready audio counts as cached on each distinct chosen-result update from the original user while the personal candidate is available, even if the cache changes. Update IDs are remembered only with that candidate. Loading articles are single-use: only a successful audio edit (`true`) counts, using the edited track's provenance. Missing or sampled-out feedback, other users' selections, expired (10 minutes), evicted or consumed candidates, and restarts can leave deliveries unobserved. Restart also drops the candidate needed to count a replay.

When a recovery receipt exists, its confirmation and both counters normally commit together. Counter failures are logged and the receipt is saved independently without resending media. A crash after Telegram accepts the send but before the SQLite commit can lose the observation; a failed metrics write can also leave a confirmed delivery uncounted. Replaying a saved position does not backfill or count it again.

## Updating external tools

The Dockerfile pins `yt-dlp` and Deno through build arguments and verifies
their published SHA-256 checksums. During the image build, the verified yt-dlp
archive (including EJS) is unpacked under `/opt/yt-dlp` and byte-compiled.
`/usr/local/bin/yt-dlp` launches this directory with isolated Python. Each
invocation still runs in a separate process. Cookie handling is unchanged.
Change `YTDLP_VERSION` or `DENO_VERSION`,
then run `./deploy.sh` to build a new image and keep the previous one available
for rollback.

## Manual launch

Requirements: Go 1.26+, a recent `yt-dlp`, `ffmpeg`, and Deno available in `PATH`.

```bash
cp .env.example .env
# Set BOT_TOKEN, then protect the file.
chmod 600 .env
go build -o musicbot ./src/bot
./musicbot
```

The bot reads `.env` from the working directory; process environment variables take precedence. By default, `cookies.txt` is loaded from the same directory. Set a different path with `YTDLP_COOKIES_FILE`.

### Isolated Telegram updates

An unreadable saved update (including malformed JSON or a mismatched update ID)
changes from `pending` to `quarantined`. Other updates continue in order within
their lanes. No raw payload is logged. The original data and any receipt remain
in SQLite until reviewed; neither startup nor dropping pending updates purges
them. Treat them like a private backup. A database read/write failure is retried,
not classified as a broken message.

`/healthz` returns HTTP 503 with `update_queue: quarantined` and
`quarantined_updates`; alert on `musicbot_updates_quarantined > 0` as well.
Docker probes `/readyz`: isolation alone does not require replacing a working
container. An actual queue access fault degrades both endpoints.

To recover one row, stop the bot, make and verify a SQLite backup and inspect
only the affected IDs in the configured database:

```sql
SELECT update_id, updated_at FROM telegram_updates WHERE status='quarantined';
```

After installing a compatible decoder or restoring the **original** payload
from a trusted copy (never substitute another command), check that the update
was not already acted on. In a maintenance window requeue just that ID, e.g.:

```sql
UPDATE telegram_updates SET status='pending', dispatched=0, updated_at=unixepoch()
WHERE update_id=12345 AND status='quarantined';
```

Restart with `DROP_PENDING_UPDATES=false`. The bot reclassifies the lane; an
unreadable row is isolated again. Do not clear the whole queue or its receipts.
