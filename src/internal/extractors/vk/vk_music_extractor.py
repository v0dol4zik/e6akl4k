"""VK Music and VK Video web session adapters for the pinned yt-dlp runtime.

The mobile page issues a web token for web.api.vk.ru, not api.vk.ru.
Tokens and playable URLs stay inside this extraction process.
"""

import hashlib
import re
from urllib.parse import urljoin, urlsplit

from yt_dlp.extractor.common import InfoExtractor
from yt_dlp.utils import ExtractorError, clean_html, int_or_none, js_to_json, urlencode_postdata


class _VKMusicBaseIE(InfoExtractor):
    _API_VERSION = "5.289"
    _MOBILE_UA = (
        "Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 "
        "(KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"
    )
    _MEDIA_DOMAINS = ("vkuseraudio.ru", "vkuseraudio.net", "userapi.com", "okcdn.ru")
    _API_DOMAINS = ("web.api.vk.ru", "web.api.vk.com")
    # okcdn-style media URLs carry no filename extension, so the content type decides.
    _AUDIO_CONTENT_TYPES = {
        "audio/mpeg": "mp3",
        "audio/mp3": "mp3",
        "audio/aac": "aac",
        "audio/mp4": "m4a",
        "audio/ogg": "ogg",
        "application/ogg": "ogg",
        "audio/opus": "opus",
        "application/vnd.apple.mpegurl": "m3u8",
        "audio/x-mpegurl": "m3u8",
    }
    _IMAGE_DOMAINS = ("userapi.com", "vkuserphoto.ru", "vkuserphoto.net")
    _MAX_TRACKS = 1000
    # VK serves a different page to a share of requests even for a working session: a guest page
    # without a web token, or an authorised page that names an API domain this adapter does not
    # talk to. Reopening the session once more usually gets the regular page, so both outcomes
    # are retried a bounded number of times before they are reported.
    _BOOTSTRAP_ATTEMPTS = 4

    @staticmethod
    def _fail(code):
        raise ExtractorError(f"vk_music:{code}", expected=True)

    @staticmethod
    def _safe_url(raw, domains):
        if not isinstance(raw, str):
            return None
        try:
            parsed = urlsplit(raw)
            host = parsed.hostname or ""
            if (
                parsed.scheme != "https"
                or parsed.username is not None
                or parsed.password is not None
                or parsed.port is not None
                or not any(host == domain or host.endswith("." + domain) for domain in domains)
            ):
                return None
        except ValueError:
            return None
        return raw

    def _probe_media_ext(self, media_url, media_id):
        """Read CDN response headers using the same networking route as extraction."""
        from yt_dlp.networking import Request
        if not self._safe_url(media_url, self._MEDIA_DOMAINS):
            return ""
        headers = {"User-Agent": self._MOBILE_UA, "Referer": self._origin + "/"}
        # Some signed URLs are GET-only. Use a one-byte range and never read
        # the body; even if the CDN ignores Range, closing keeps this a probe.
        response = self._request_webpage(
            Request(media_url, headers={**headers, "Range": "bytes=0-0"},
                    extensions={"timeout": 8}),
            media_id, note="Checking VK audio format", fatal=False, errnote=False,
        )
        if not response:
            return ""
        try:
            if not self._safe_url(response.url, self._MEDIA_DOMAINS):
                self._fail("unsafe_url")
            content_type = response.headers.get("Content-Type") or ""
            return self._AUDIO_CONTENT_TYPES.get(content_type.split(";", 1)[0].strip().lower(), "")
        finally:
            response.close()

    def _bootstrap(self, media_id):
        self._origin = "https://m.vk.ru"
        if not self._get_cookies(self._origin) and self._get_cookies("https://m.vk.com"):
            self._origin = "https://m.vk.com"
        domain = "." + urlsplit(self._origin).hostname.removeprefix("m.")
        self._set_cookie(domain, "remixaudio_show_alert_today", "0")
        self._set_cookie(domain, "remixmdevice", "1920/1080/2/!!-!!!!")
        guest = unexpected = 0
        for attempt in range(self._BOOTSTRAP_ATTEMPTS):
            page = self._download_webpage(
                self._origin + "/", media_id, note="Opening VK Music session" if attempt == 0 else "Reopening VK Music session",
                headers={"User-Agent": self._MOBILE_UA},
            )
            state = self._search_json(
                r"\b(?:window\.)?vk\s*=", page, "VK session", media_id,
                transform_source=js_to_json, default={},
            )
            token = state.get("webToken")
            if not isinstance(token, dict) or not int_or_none(state.get("id")) or token.get("is_anonym"):
                # A guest page: the session may be missing, or VK answered with the guest variant.
                guest += 1
                self._token = ""
                continue
            token_value = token.get("access_token")
            domain = (state.get("apiConfigDomains") or {}).get("apiDomain")
            if domain not in self._API_DOMAINS or not isinstance(token_value, str) or not token_value:
                # Authorised, but for an API this adapter does not speak: ask for the page again.
                unexpected += 1
                self._token = ""
                continue
            self._token = token_value
            self._api_domain = domain
            return
        if guest and not unexpected:
            self._fail("session")
        if unexpected and not guest:
            self._fail("protocol")
        # Both variants were served: the session exists, so this is VK's inconsistency.
        self._fail("protocol")

    def _api(self, method, media_id, fields, refresh=True):
        payload = self._download_json(
            f"https://{self._api_domain}/method/{method}", media_id,
            note=f"Reading VK Music ({method})",
            data=urlencode_postdata({**fields, "v": self._API_VERSION, "access_token": self._token}),
            headers={
                "User-Agent": self._MOBILE_UA,
                "Origin": self._origin,
                "Referer": self._origin + "/",
                "Content-Type": "application/x-www-form-urlencoded",
            },
        )
        if not isinstance(payload, dict):
            self._fail("protocol")
        error = payload.get("error")
        if error:
            code = int_or_none(error.get("error_code")) if isinstance(error, dict) else None
            if code in (5, 27, 28):
                if refresh:
                    self._bootstrap(media_id)
                    return self._api(method, media_id, fields, refresh=False)
                self._fail("session")
            if code in (6, 9, 29):
                self._fail("rate_limit")
            if code in (14, 17, 24, 25):
                self._fail("challenge")
            if code in (15, 18, 100, 200, 201):
                self._fail("unavailable")
            self._fail("protocol")
        if "response" not in payload:
            self._fail("protocol")
        return payload["response"]

    @staticmethod
    def _source_id(row):
        if not isinstance(row, dict):
            return None
        owner, audio = int_or_none(row.get("owner_id")), int_or_none(row.get("id"))
        if not owner or not audio or audio < 0:
            return None
        return f"{owner}_{audio}"

    def _metadata(self, row):
        source_id = self._source_id(row)
        if not source_id:
            self._fail("protocol")
        title = clean_html(row.get("title")) or "VK Music"
        artist = clean_html(row.get("artist"))
        duration = int_or_none(row.get("duration"))
        access = row.get("access_key")
        access = access if isinstance(access, str) and re.fullmatch(r"[A-Za-z0-9-]{1,128}", access) else ""
        page = f"https://vk.ru/audio{source_id}" + (f"_{access}" if access else "")
        thumb = row.get("thumb") or (row.get("album") or {}).get("thumb") or {}
        thumbnail = None
        small_thumbnail = None
        if isinstance(thumb, dict):
            for size in (1200, 600, 300, 270, 135, 68, 34):
                thumbnail = self._safe_url(thumb.get(f"photo_{size}"), self._IMAGE_DOMAINS)
                if thumbnail:
                    break
            for size in (300, 270, 600, 135, 68):
                small_thumbnail = self._safe_url(thumb.get(f"photo_{size}"), self._IMAGE_DOMAINS)
                if small_thumbnail:
                    break
        return {
            "id": source_id,
            "title": title,
            "track": title,
            "artist": artist,
            "uploader": artist,
            "duration": duration,
            "thumbnail": thumbnail,
            "small_thumbnail": small_thumbnail,
            "webpage_url": page,
        }

    def _track_result(self, row):
        result = self._metadata(row)
        if any(row.get(key) for key in ("is_preview", "isPreview", "is_partial", "isPartial")):
            self._fail("preview_only")
        if not result["duration"] or result["duration"] < 1:
            self._fail("protocol")
        raw = row.get("url")
        if not raw:
            self._fail("unavailable")
        media_url = self._safe_url(raw, self._MEDIA_DOMAINS)
        if not media_url:
            self._fail("unsafe_url")
        path = urlsplit(media_url).path
        name = path.rsplit("/", 1)[-1]
        ext = name.rsplit(".", 1)[1].lower() if "." in name else ""
        if not ext:
            # CDN URLs without a filename extension: the media server knows the container.
            ext = self._probe_media_ext(media_url, result["id"])
        if ext == "m3u8":
            formats = self._extract_m3u8_formats(
                media_url, result["id"], ext="m4a", m3u8_id="hls",
                headers={"Referer": self._origin + "/", "User-Agent": self._MOBILE_UA},
            )
            for fmt in formats:
                if not self._safe_url(fmt.get("url"), self._MEDIA_DOMAINS):
                    self._fail("unsafe_url")
                fmt["vcodec"] = "none"
        elif ext in ("mp3", "m4a", "aac", "ogg", "opus"):
            formats = [{"url": media_url, "format_id": "source", "ext": ext, "vcodec": "none"}]
        else:
            self._fail("protocol")
        result["formats"] = formats
        result["http_headers"] = {"Referer": self._origin + "/", "User-Agent": self._MOBILE_UA}
        return result


class VKMusicIE(_VKMusicBaseIE):
    IE_NAME = "vk_music"
    _VALID_URL = (
        r"https?://(?:(?:www|m|music)\.)?vk\.(?:ru|com)/audio"
        r"(?P<id>-?[1-9]\d*_[1-9]\d*)(?:_(?P<access>[A-Za-z0-9-]{1,128}))?(?:[/?#]|$)"
    )

    def _real_extract(self, url):
        match = self._match_valid_url(url)
        media_id, access = match.group("id", "access")
        self._bootstrap(media_id)
        rows = self._api("audio.getById", media_id, {"audios": media_id + (f"_{access}" if access else "")})
        if not isinstance(rows, list):
            self._fail("protocol")
        row = next((row for row in rows if self._source_id(row) == media_id), None)
        if row is None:
            self._fail("unavailable")
        return self._track_result(row)


class VKMusicPlaylistIE(_VKMusicBaseIE):
    IE_NAME = "vk_music:playlist"
    _VALID_URL = (
        r"https?://(?:(?:www|m|music)\.)?vk\.(?:ru|com)/(?:music/album/|audio_playlist)"
        r"(?P<id>(?P<owner>-?[1-9]\d*)_(?P<album>[1-9]\d*))(?:_(?P<access>[A-Za-z0-9-]{1,128}))?(?:[/?#]|$)"
    )

    def _real_extract(self, url):
        match = self._match_valid_url(url)
        media_id, owner, album, access = match.group("id", "owner", "album", "access")
        self._bootstrap(media_id)
        fields = {"owner_id": owner, "playlist_id": album}
        if access:
            fields["access_key"] = access
        album_info = self._api("audio.getPlaylistById", media_id, fields)
        if not isinstance(album_info, dict):
            self._fail("protocol")
        title = clean_html(album_info.get("title")) or "VK Music"
        entries = []
        offset = 0
        while True:
            fields = {"owner_id": owner, "album_id": album, "offset": offset, "count": 100}
            if access:
                fields["access_key"] = access
            page = self._api("audio.get", media_id, fields)
            if not isinstance(page, dict) or not isinstance(page.get("items"), list):
                self._fail("protocol")
            count = int_or_none(page.get("count"))
            rows = page["items"]
            if count is None or count < 0:
                self._fail("protocol")
            if count > self._MAX_TRACKS or offset + len(rows) > self._MAX_TRACKS:
                self._fail("too_large")
            if not rows and offset < count:
                self._fail("protocol")
            for row in rows:
                if not self._source_id(row):
                    self._fail("protocol")
                info = self._metadata(row)
                entries.append(self.url_result(
                    info["webpage_url"], VKMusicIE, video_id=info["id"],
                    video_title=info["title"], artist=info["artist"],
                    duration=info["duration"], thumbnail=info["thumbnail"],
                ))
            offset += len(rows)
            if offset >= count:
                break
        return self.playlist_result(entries, media_id, title)


class VKSessionVideoIE(_VKMusicBaseIE):
    """Signed-in fallback for a direct video/clip that VK explicitly gated at login."""

    IE_NAME = 'vk_video'
    # Go supplies only a numeric identity. No `list`, access key or user-provided
    # host ever enters an authenticated request, even for a shared clip URL.
    _VALID_URL = r'https://vk\.ru/video(?P<id>-?[1-9][0-9]{0,18}_[1-9][0-9]{0,18})\Z'
    _VIDEO_DOMAINS = ('okcdn.ru', 'vkuserlive.net', 'vkuser.net', 'userapi.com')

    @staticmethod
    def _fail(code):
        raise ExtractorError(f'vk_video:{code}', expected=True)

    def _check_audio_urls(self, fmt):
        # DASH can override the manifest origin per representation or fragment.
        if not self._safe_url(fmt.get('url'), self._VIDEO_DOMAINS):
            self._fail('unsafe_url')
        base = fmt.get('fragment_base_url')
        for fragment in fmt.get('fragments') or ():
            target = fragment.get('url')
            if not target:
                if not self._safe_url(base, self._VIDEO_DOMAINS) or not fragment.get('path'):
                    self._fail('unsafe_url')
                target = urljoin(base, fragment['path'])
            if not self._safe_url(target, self._VIDEO_DOMAINS):
                self._fail('unsafe_url')

    def _real_extract(self, url):
        video_id = self._match_id(url)
        self._bootstrap(video_id)
        response = self._api('video.get', video_id, {'videos': video_id, 'extended': 1})
        items = response.get('items') if isinstance(response, dict) else None
        if not isinstance(items, list):
            self._fail('protocol')
        video = items[0] if len(items) == 1 else None
        if not isinstance(video, dict) or f"{video.get('owner_id')}_{video.get('id')}" != video_id:
            self._fail('unavailable')
        if video.get('is_deleted') or video.get('deleted'):
            self._fail('deleted')
        # Being able to play something as the operator does not authorize the
        # bot to share it. Require affirmative download AND repost permissions.
        download = video.get('download')
        if (video.get('is_private') or video.get('access_key') or video.get('is_hidden')
                or video.get('privacy_view', 'all') != 'all' or video.get('is_closed')
                or video.get('can_view', 1) != 1 or video.get('can_download') in (0, '0', 'false')
                or video.get('can_repost') != 1 or not isinstance(download, dict)
                or download.get('can_download_to_device') is not True):
            self._fail('private')
        duration = int_or_none(video.get('duration'))
        if not duration or duration < 1 or video.get('live') or video.get('type') not in ('video', 'short_video'):
            self._fail('unavailable')
        files = video.get('files')
        if not isinstance(files, dict):
            self._fail('unavailable')
        formats = []
        for name in ('dash_sep', 'dash_webm'):
            manifest = self._safe_url(files.get(name), self._VIDEO_DOMAINS)
            if not manifest:
                continue
            for fmt in self._extract_mpd_formats(manifest, video_id, fatal=False):
                if fmt.get('vcodec') != 'none' or fmt.get('has_drm'):
                    continue
                self._check_audio_urls(fmt)
                formats.append(fmt)
            if formats:
                break
        if not formats:
            self._fail('unavailable')
        title = (clean_html(video.get('title') or video.get('description') or '') or '').strip() or f'VK {video_id}'
        return {
            'id': video_id,
            'title': title.splitlines()[0][:160],
            'duration': duration,
            'formats': formats,
            'webpage_url': url,
        }
