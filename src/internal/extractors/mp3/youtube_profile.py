"""Bounded, numeric-only timings for one isolated yt-dlp invocation."""

import time
from contextlib import suppress

from yt_dlp.postprocessor import PostProcessor


class MusicBotProfilePP(PostProcessor):
    """Instrument this downloader only, without verbose output or response bodies."""

    def __init__(self, downloader, search=None):
        super().__init__(downloader)
        self.search = search == '1'
        self.collecting = True
        self.urls = set()
        self.http = self.repeated = self.opens = 0
        self.cache_reads = self.cache_values = 0
        self.deno = self.pot = self.http_time = 0
        self.deno_calls = self.deno_max = 0
        self.headers = None
        self.media = False
        self._urlopen = downloader.urlopen
        downloader.urlopen = self._open
        if self.search:
            # stdout is reserved for --dump-single-json. A flat playlist
            # may never run pre_process, so flush once at process close.
            downloader.add_close_hook(lambda: self._report(downloader.to_stderr))
        else:
            downloader.add_post_processor(_ArmTransferPP(self), when='before_dl')
            downloader.add_progress_hook(self._progress)
            self._cache_load = downloader.cache.load
            downloader.cache.load = self._load
            self._get_ie = downloader.get_info_extractor
            downloader.get_info_extractor = self._extractor

    def _open(self, request):
        if self.collecting:
            # Only ephemeral, process-salted hashes for repeated URL counts.
            # Same endpoint does not imply the same POST body or redundant IO.
            url = getattr(request, 'url', request)
            if isinstance(url, str):
                key = hash(url)
                self.repeated += key in self.urls
                if len(self.urls) < 1024:
                    self.urls.add(key)
            self.http += 1
            start = time.monotonic_ns()
            try:
                return self._urlopen(request)
            finally:
                self.http_time += time.monotonic_ns() - start
        if not self.media:
            return self._urlopen(request)
        self.opens += 1
        start = time.monotonic_ns()
        response = self._urlopen(request)
        self.headers = start, time.monotonic_ns()
        return response

    def _load(self, *args, **kwargs):
        value = self._cache_load(*args, **kwargs)
        if self.collecting:
            self.cache_reads += 1
            self.cache_values += value is not None
        return value

    def _extractor(self, key):
        ie = self._get_ie(key)
        if key == 'Youtube':
            self._downloader.get_info_extractor = self._get_ie
            # The pinned extractor constructs its providers in _real_initialize.
            # Optional, instance-local wrappers; a missing hook is not a failure.
            original = getattr(ie, '_real_extract', None)
            if original:
                def extract(*args, **kwargs):
                    ie._real_extract = original
                    with suppress(AttributeError, TypeError):
                        self._time(ie._pot_director, 'get_po_token', 'pot')
                    with suppress(AttributeError, TypeError):
                        for provider in ie._jsc_director.providers.values():
                            self._time(provider, '_run_deno', 'deno')
                    return original(*args, **kwargs)
                ie._real_extract = extract
        return ie

    def _time(self, target, method, field):
        original = getattr(target, method, None)
        if not callable(original):
            return

        def timed(*args, **kwargs):
            start = time.monotonic_ns()
            try:
                return original(*args, **kwargs)
            finally:
                elapsed = time.monotonic_ns() - start
                setattr(self, field, getattr(self, field) + elapsed)
                if field == 'deno':
                    self.deno_calls += 1
                    self.deno_max = max(self.deno_max, elapsed)
        setattr(target, method, timed)

    def _report(self, write):
        self.collecting = False
        self.urls.clear()
        values = (self.http, self.repeated, self.http_time // 1000000, self.cache_reads,
                  self.cache_values, self.deno // 1000000, self.pot // 1000000,
                  self.deno_calls, self.deno_max // 1000000)
        write('__MUSICBOT_EVENT__/profile:' + ':'.join(map(str, values)))

    def run(self, info):
        if self.collecting and not self.search:
            self._report(self._downloader.to_stdout)
        return [], info

    def _progress(self, event):
        if not self.media or event.get('status') != 'downloading' or not event.get('downloaded_bytes'):
            return
        self.media = False
        # No ambiguous attribution across retries, fragments or resumed data.
        if self.opens == 1 and self.headers:
            start, headers = self.headers
            read = time.monotonic_ns() - headers
            self._downloader.to_stdout(
                f'__MUSICBOT_EVENT__/block:{(headers-start)//1000000}:{read//1000000}')


class _ArmTransferPP(PostProcessor):
    def __init__(self, profile):
        super().__init__(profile._downloader)
        self.profile = profile

    def run(self, info):
        self.profile.media = info.get('protocol') in ('http', 'https') and not info.get('requested_formats')
        return [], info
