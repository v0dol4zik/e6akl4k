"""Offline checks of VK session bootstrap and video permissions (no network).

Runs with a stub ``yt_dlp`` package so the adapter can be imported outside the release image.
"""
import ast
import json
import importlib.util
import sys
import re
import types
from pathlib import Path

SRC = Path(sys.argv[1]).read_text()
ast.parse(SRC)


class ExtractorError(Exception):
    def __init__(self, msg, expected=False):
        super().__init__(msg)
        self.expected = expected


def js_to_json(text):  # the adapter's pages are already JSON in this harness
    return text


def int_or_none(value):
    try:
        return int(value)
    except (TypeError, ValueError):
        return None


def clean_html(value):
    return value


def urlencode_postdata(data):
    return "&".join(f"{k}={v}" for k, v in data.items()).encode()


yt_dlp = types.ModuleType("yt_dlp")
extractor = types.ModuleType("yt_dlp.extractor")
common = types.ModuleType("yt_dlp.extractor.common")
utils = types.ModuleType("yt_dlp.utils")
utils.ExtractorError = ExtractorError
utils.clean_html = clean_html
utils.int_or_none = int_or_none
utils.js_to_json = js_to_json
utils.urlencode_postdata = urlencode_postdata
class _IE:
    def __init__(self, downloader=None):
        pass

    def _search_json(self, pattern, string, name, video_id, transform_source=None, default=...):
        try:
            return json.loads(transform_source(string) if transform_source else string)
        except ValueError:
            if default is ...:
                raise ExtractorError("no state")
            return default


common.InfoExtractor = _IE
sys.modules.update({"yt_dlp": yt_dlp, "yt_dlp.extractor": extractor,
                    "yt_dlp.extractor.common": common, "yt_dlp.utils": utils})

spec = importlib.util.spec_from_loader("vk_music", loader=None)
module = importlib.util.module_from_spec(spec)
exec(compile(SRC, "vk_music_extractor.py", "exec"), module.__dict__)

GOOD = '{"id": 1, "webToken": {"access_token": "t"}, "apiConfigDomains": {"apiDomain": "web.api.vk.ru"}}'
OTHER_API = '{"id": 1, "webToken": {"access_token": "t"}, "apiConfigDomains": {"apiDomain": "api.vk.ru"}}'
GUEST = '{"id": 0, "webToken": {"is_anonym": true}}'


def run(pages):
    page_list = list(pages)
    instance = module.VKMusicIE()
    instance._get_cookies = lambda origin: [object()]
    instance._set_cookie = lambda *args: None
    calls = []

    def download(url, video_id, note=None, headers=None, **kwargs):
        calls.append(note)
        return page_list.pop(0) if page_list else GOOD

    instance._download_webpage = download
    outcome = "ok"
    try:
        instance._bootstrap("1_1")
    except ExtractorError as error:
        outcome = str(error)
    return outcome, len(calls), instance._api_domain if outcome == "ok" else None


cases = [
    ("regular page", [GOOD], "ok", 1),
    ("other API domain, then regular", [OTHER_API, GOOD], "ok", 2),
    ("guest page, then regular", [GUEST, GOOD], "ok", 2),
    ("three other-API pages, then regular", [OTHER_API, OTHER_API, OTHER_API, GOOD], "ok", 4),
    ("always guest", [GUEST] * 6, "vk_music:session", 4),
    ("always other API domain", [OTHER_API] * 6, "vk_music:protocol", 4),
    ("mixed guest and other API, never regular", [GUEST, OTHER_API] * 3, "vk_music:protocol", 4),
]
failures = 0
for name, pages, want, want_calls in cases:
    outcome, calls, api = run(pages)
    ok = outcome == want and calls == want_calls and (api is None or api == "web.api.vk.ru")
    failures += not ok
    print(("PASS" if ok else "FAIL"), name, "->", outcome, f"requests={calls}", f"api={api}")
print("attempts setting:", module._VKMusicBaseIE._BOOTSTRAP_ATTEMPTS)

# Direct VK video fallback uses the same authenticated session as VK Music.
# Exercise the real plugin without loading any cookie files or contacting VK.
VIDEO_URL = "https://vk.ru/video-12_34"
MPD = "https://media.okcdn.ru/path/stream.mpd"
AUDIO = {"url": MPD, "vcodec": "none", "fragment_base_url": MPD,
         "fragments": [{"path": "0.m4a"}, {"url": "https://a.okcdn.ru/1.m4a"}]}
VIDEO = {"owner_id": -12, "id": 34, "type": "short_video", "duration": 37,
         "description": "Clip title\nnot the title", "download": {"can_download_to_device": True},
         "can_repost": 1, "files": {"dash_sep": MPD}}


def check_video(overrides, audio=AUDIO, api_error=None):
    instance = module.VKSessionVideoIE()
    instance._match_id = lambda url: re.fullmatch(instance._VALID_URL, url)["id"]
    instance._get_cookies = lambda origin: [object()]
    instance._set_cookie = lambda *args: None
    instance._download_webpage = lambda *args, **kwargs: GOOD
    manifests = []

    def api(url, video_id, data, **kwargs):
        assert url == "https://web.api.vk.ru/method/video.get"
        assert video_id == "-12_34" and data.startswith(b"videos=-12_34&extended=1&")
        if api_error:
            return {"error": {"error_code": api_error}}
        return {"response": {"items": [dict(VIDEO, **overrides)]}}

    def parse_manifest(url, video_id, fatal=True):
        assert url == MPD and video_id == "-12_34"
        manifests.append(url)
        return [dict(AUDIO, vcodec="avc1"), dict(AUDIO, has_drm=True), audio]

    instance._download_json = api
    instance._extract_mpd_formats = parse_manifest
    try:
        info = instance._real_extract(VIDEO_URL)
    except ExtractorError as error:
        return str(error), len(manifests)
    assert info["formats"] == [AUDIO] and info["id"] == "-12_34"
    assert info["title"] == "Clip title" and info["duration"] == 37
    assert info["webpage_url"] == VIDEO_URL and not info.get("artist")
    return "ok", len(manifests)


assert not re.fullmatch(module.VKSessionVideoIE._VALID_URL, VIDEO_URL + "?list=secret")
assert check_video({}) == ("ok", 1)
assert check_video({"type": "video"}) == ("ok", 1)
assert check_video({"id": 35}) == ("vk_video:unavailable", 0)
assert check_video({"deleted": 1}) == ("vk_video:deleted", 0)
assert check_video({"files": {"dash_sep": "https://okcdn.ru.invalid/a"}}) == ("vk_video:unavailable", 0)
assert check_video({}, api_error=5) == ("vk_video:session", 0)
assert check_video({}, api_error=15) == ("vk_video:unavailable", 0)
for denied in (
        {"is_private": True}, {"is_hidden": 1}, {"can_view": 0}, {"access_key": "key"},
        {"can_repost": 0}, {"privacy_view": "friends"}, {"download": None},
        {"download": {"can_download_for_offline_view": True}}, {"can_download": 0},
        {"download": {"can_download_to_device": False}}):
    assert check_video(denied) == ("vk_video:private", 0), denied
for unsafe in (
        {"url": "https://foreign.invalid/stream"}, {"fragment_base_url": "http://media.okcdn.ru"},
        {"fragments": [{"path": "//foreign.invalid/fragment"}]},
        {"fragments": [{"url": "https://foreign.invalid/fragment"}]}):
    assert check_video({}, dict(AUDIO, **unsafe)) == ("vk_video:unsafe_url", 1)
assert check_video({}, dict(AUDIO, has_drm=True)) == ("vk_video:unavailable", 1)
print("PASS VK video identity, permissions, session errors and audio-only DASH")
sys.exit(1 if failures else 0)
