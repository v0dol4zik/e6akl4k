# e6akl4k

[Russian](README.ru.md)

e6akl4k is a self-hosted Telegram bot for finding and downloading music.

Bot on Telegram: [@e6akl4k_bot](https://t.me/e6akl4k_bot).

The project is maintained by people and includes
[AI-generated code](docs/ai-code-badge.md).

## Usage

- Send a query such as `Lunar Abyss - Lchavasse` in a private chat. Pick a
  YouTube result, then choose the format and quality when prompted.
- Send a supported link to download audio from its source, such as YouTube or
  Newgrounds. Yandex Music downloads require a valid session. Track links from
  Spotify, Apple Music, Deezer, and Tidal are used to find matches on YouTube,
  not to download from those services.
- Send a private voice message with 5 to 20 seconds of music. The bot accepts
  recordings of 3 to 60 seconds and up to 2 MiB. It uses Shazam to identify the
  song, then searches YouTube. It sends a confident match using the MP3 320
  preset or offers a choice if the match is uncertain. The Docker image includes
  recognition support. For native installations, see the
  [recognition setup guide](docs/configuration.md#music-recognition). No Shazam
  API key is required.

The bot supports albums, playlists, and ZIP delivery. Available formats are
MP3, FLAC, M4A, and OGG. Use `/history` for recent downloads, `/export` for
track lists, and `/cover` for artwork. The bot can reuse files already uploaded
to Telegram. [Inline search](docs/configuration.md#inline-mode) and Last.fm
track lists through `/lastfm` require configuration.

## Self-hosting

For Docker deployment, use a Debian or Ubuntu server with root or `sudo`
access. Create a bot with [@BotFather](https://t.me/BotFather) to get its token
(`BOT_TOKEN`), then clone the repository:

```sh
git clone https://github.com/v0dol4zik/e6akl4k.git
cd e6akl4k
```

See the [deployment guide](docs/deployment.md) for Docker setup and updates.
Before running `bootstrap.sh`, verify that you can log in with an SSH key: the
script can disable password authentication. Compose requires `vk-cookies.txt`
and `yandex-cookies.txt` next to `docker-compose.yml` even if you do not use
those music services. Bootstrap does not create these files. Keep a separate
backup and recovery plan; do not rely on the scripts to roll back a failed
deployment.

On a VPS, YouTube may require
[Netscape-format cookies](docs/deployment.md#youtube-cookies). See the
[configuration guide](docs/configuration.md) for environment settings and
[manual launch](docs/deployment.md#manual-launch) to run without Docker.
