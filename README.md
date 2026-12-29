<p align="center">
  <img src="assets/e6akl4k.svg" width="400" alt="e6akl4k">
</p>

<p align="center">
  A self-hosted Telegram bot for finding and downloading music.
</p>

<p align="center">
  <a href="docs/ai-code-badge.md"><img src="assets/ai-code-badge.svg" alt="AI code: human-maintained"></a>
</p>

<p align="center">
  <a href="#english">English</a> | <a href="#русский">Русский</a>
</p>

## English

`e6akl4k` is a self-hosted Telegram bot for finding and downloading music. It can search for tracks by name: for example, send `Lunar Abyss - Lchavasse` and the bot will show the results it found on YouTube - pick the right one, choose the download quality, and receive the finished track file.

The bot downloads tracks directly from supported sources, including Newgrounds and Yandex Music. Yandex Music requires a valid session. Public VK videos and clips work without cookies. If VK requires sign-in, the bot can use the [VK Music session](docs/deployment.md#vk-video-and-clips) when downloading and sharing are allowed. The bot uses Spotify, Apple Music, Deezer, and Tidal links to search for matching tracks on YouTube.

The bot supports albums, playlists, inline search, MP3, FLAC, M4A, OGG, download history, Telegram file caching, and tracklist and cover export. Last.fm lists are available when the operator configures a working [API key](docs/configuration.md).

To edit a track, reply to it in private with `/edit New title`. Send `/edit` on its own for guided title, artist and album editing. The bot returns a separate copy with the new tags and the original audio.

Send a voice message with 5-20 seconds of music playing in the private chat: the bot will recognize the song through Shazam and send the full track as MP3 320. Recordings of 3 to 60 seconds and up to 2 MiB are accepted. If the YouTube match is uncertain, the bot will offer versions to choose from. Docker includes recognition support; [native setup](docs/configuration.md#music-recognition) uses Python and `requirements-shazam.txt`, with no Shazam API key.

Try an existing instance: [@e6akl4k_bot](https://t.me/e6akl4k_bot)

### Host your own instance

You will need a Debian or Ubuntu server with root or `sudo` access:

1. Create a Telegram bot with [@BotFather](https://t.me/BotFather) and copy its token.
2. Clone and deploy the project:

```bash
git clone https://github.com/v0dol4zik/e6akl4k.git
cd e6akl4k
chmod +x bootstrap.sh deploy.sh rollback.sh
BOT_TOKEN='your-bot-token' ./bootstrap.sh
./deploy.sh
```

`bootstrap.sh` installs Docker and prepares persistent storage. YouTube may require a Netscape-format cookies file on VPS hosts; pass it during setup with `COOKIES_FILE=/path/to/cookies.txt`.

Before upgrading, check the [changelog](CHANGELOG.md) and [back up SQLite](docs/deployment.md#sqlite-schema-upgrades). After pulling, rerun `./bootstrap.sh` before `./deploy.sh` if `vk-cookies.txt` or `yandex-cookies.txt` is missing. Both files must exist, even if empty.

For subsequent updates:

```bash
git pull --ff-only origin main
./deploy.sh
```

## Русский

`e6akl4k` - self-hosted Telegram-бот для поиска и скачивания музыки. Бот умеет искать треки по запросу, например: `Lunar Abyss - Lchavasse` бот выдаст результаты которые он нашел на Youtube и из них можно выбрать один - выбрать качество скачивания - и затем получить файл трека

Бот скачивает треки напрямую с поддерживаемых сервисов, включая Newgrounds и Яндекс Музыку. Для Яндекс Музыки нужна действующая сессия. Открытые видео и клипы VK работают без cookies. Если VK требует входа, бот может использовать [сессию VK Музыки](docs/deployment.md#vk-video-and-clips), когда разрешены скачивание и репост. По ссылкам Spotify, Apple Music, Deezer и Tidal бот ищет подходящие треки на YouTube.

Бот поддерживает альбомы, плейлисты, inline-поиск, MP3, FLAC, M4A, OGG, историю загрузок, кэш Telegram, экспорт треклистов и обложек. Списки Last.fm доступны, если администратор настроил рабочий [ключ API](docs/configuration.md).

Чтобы поменять название внутри файла, ответь на трек в личке командой `/edit Новое название`. Команда `/edit` без аргументов поможет изменить название, исполнителя и альбом по шагам. Бот вернёт отдельную копию без перекодирования.

Отправь в личный чат голосовое с 5-20 секундами звучащей музыки: бот распознает песню через Shazam и пришлёт полный трек в MP3 320. Принимаются записи от 3 до 60 секунд размером до 2 МиБ. Если совпадение на YouTube сомнительное, бот предложит выбрать версию. В Docker всё уже установлено; для [нативного запуска](docs/configuration.md#music-recognition) нужны Python и `requirements-shazam.txt`, ключ Shazam не требуется.

Попробуй существующий инстанс: [@e6akl4k_bot](https://t.me/e6akl4k_bot)

### Как захостить свой инстанс

Тебе понадобится сервер с Debian или Ubuntu и доступом root или `sudo`:

1. Создай Telegram-бота через [@BotFather](https://t.me/BotFather) и скопируй его токен.
2. Склонируй и разверни проект:

```bash
git clone https://github.com/v0dol4zik/e6akl4k.git
cd e6akl4k
chmod +x bootstrap.sh deploy.sh rollback.sh
BOT_TOKEN='токен-твоего-бота' ./bootstrap.sh
./deploy.sh
```

`bootstrap.sh` установит Docker и подготовит постоянное хранилище. На VPS YouTube может потребовать cookies в формате Netscape; их можно передать при установке через `COOKIES_FILE=/путь/к/cookies.txt`.

Перед обновлением прочитай [список изменений](CHANGELOG.md) и [сделай резервную копию SQLite](docs/deployment.md#sqlite-schema-upgrades). Если нет `vk-cookies.txt` или `yandex-cookies.txt`, после `git pull` и до `./deploy.sh` повторно выполни `./bootstrap.sh`. Оба файла должны существовать, даже если они пустые.

Для последующих обновлений:

```bash
git pull --ff-only origin main
./deploy.sh
```
