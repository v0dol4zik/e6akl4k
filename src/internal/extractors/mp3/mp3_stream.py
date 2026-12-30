"""Overlap a single WebM/Opus transfer with the usual MP3 BEST encode."""

import hashlib
import math
import os
import subprocess
import threading
import time
from contextlib import suppress

from yt_dlp.postprocessor.ffmpeg import FFmpegPostProcessor
from yt_dlp.utils import PostProcessingError, replace_extension


class MusicBotMP3StreamPP(FFmpegPostProcessor):
    """Speculative only: leave ExtractAudio, metadata and artwork in the PP chain."""

    def __init__(self, downloader):
        super().__init__(downloader)
        self.worker = None
        self.done = threading.Event()
        self.aborted = False
        self.digest = None
        self.overlap = 0
        self.pp_start = {}
        downloader.add_postprocessor_hook(self._postprocess)
        downloader.add_progress_hook(self._progress)
        downloader.add_close_hook(self._discard)
        # Single YouTube downloads only. Construction precedes extraction.
        downloader.to_stdout('__MUSICBOT_EVENT__/ready')

    # yt-dlp runs ThumbnailsConvertor in before_dl, not after transfer.
    # Stick to a closed set of names. Never print the hook's info_dict.
    _stages = {
        'ThumbnailsConvertor': 'cover_convert',
        'MusicBotMP3Stream': 'mp3_finish',
        'ExtractAudio': 'audio_extract',
        'Metadata': 'audio_tags',
        'EmbedThumbnail': 'cover_embed',
    }

    def _postprocess(self, event):
        name = self._stages.get(event.get('postprocessor'))
        if not name:
            return
        if event.get('status') == 'started':
            self.pp_start[name] = time.monotonic()
        elif event.get('status') == 'finished':
            start = self.pp_start.pop(name, None)
            if start is not None:
                ms = int((time.monotonic() - start) * 1000)
                self._downloader.to_stdout(f'__MUSICBOT_EVENT__/pp:{name}:{ms}')

    def _progress(self, event):
        if self.worker is not None:
            if event['status'] == 'finished' and event.get('filename') == self.source:
                self.overlap = time.monotonic() - self.started
                self.done.set()
            return
        info = event.get('info_dict') or {}
        if (event['status'] != 'downloading' or info.get('extractor') != 'youtube'
                or info.get('ext') != 'webm' or info.get('acodec') != 'opus'
                or info.get('vcodec') != 'none' or info.get('is_live')
                or info.get('protocol') not in ('http', 'https', 'http_dash_segments')):
            return
        # Open the growing file before yt-dlp renames it. Do not feed FFmpeg
        # from this hook: backpressure would stall the network downloader.
        self.source = event.get('filename')
        if not self.source or event.get('tmpfilename') != self.source + '.part':
            return
        try:
            stream = open(event['tmpfilename'], 'rb')
        except OSError:
            return
        self.temp = self.source + '.encoding.part'
        self.started = time.monotonic()
        self.worker = threading.Thread(target=self._encode, args=(stream,), daemon=True)
        try:
            self.worker.start()
        except RuntimeError:
            stream.close()
            self.worker = None

    def _encode(self, stream):
        digest = hashlib.sha256()
        with stream:
            try:
                # Local stdin only. Inherit yt-dlp's process group for cancellation.
                cmd = [self.executable or 'ffmpeg', '-nostdin', '-y', '-v', 'error', '-xerror',
                       '-protocol_whitelist', 'pipe', '-f', 'matroska', '-i', 'pipe:0',
                       '-map', '0:a:0', '-vn', '-c:a', 'libmp3lame', '-q:a', '0',
                       '-abort_on', 'empty_output', '-f', 'mp3', 'file:' + self.temp]
                with subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.DEVNULL,
                                      stderr=subprocess.DEVNULL) as proc:
                    with proc.stdin:
                        while True:
                            # Check before read: a final write can race with temporary EOF.
                            if self.aborted:
                                proc.kill()
                                return
                            finished = self.done.is_set()
                            block = stream.read(65536)
                            if block:
                                proc.stdin.write(block)
                                digest.update(block)
                            elif finished:
                                break
                            else:
                                self.done.wait(0.05)
                if proc.returncode == 0:
                    self.encode_ms = int((time.monotonic() - self.started) * 1000)
                    self.digest = digest.digest()
            except OSError:
                pass  # The normal file-based encoder is still available.

    def _discard(self):
        if self.worker is not None:
            self.aborted = True
            self.done.set()
            self.worker.join()
            self.worker = None
            with suppress(OSError):
                os.remove(self.temp)

    def run(self, info):
        if self.worker is None:
            return [], info
        try:
            if not self.done.is_set() or self.source != info['filepath']:
                return [], info
            self.worker.join()
            if self.digest is None:
                return [], info
            # A range retry may have restarted or rewritten the .part file.
            # Never publish an encode of anything but the final downloaded bytes.
            final = hashlib.sha256()
            with open(self.source, 'rb') as source:
                for block in iter(lambda: source.read(262144), b''):
                    final.update(block)
            if final.digest() != self.digest:
                return [], info
            probe = self.get_metadata_object(self.temp, ['-select_streams', 'a:0'])
            duration = float(probe['format']['duration'])
            if (probe['streams'][0]['codec_name'] != 'mp3' or not math.isfinite(duration) or duration <= 0
                    or (info.get('duration') and abs(duration - float(info['duration'])) > 2)):
                return [], info
            dest = replace_extension(self.source, 'mp3', 'webm')
            os.replace(self.temp, dest)
        except (OSError, KeyError, IndexError, TypeError, ValueError, PostProcessingError):
            return [], info
        finally:
            self._discard()
        info.update(filepath=dest, ext='mp3')
        self._downloader.to_stdout(f'__MUSICBOT_EVENT__/mp3_overlap:{int(self.overlap * 1000)}')
        self._downloader.to_stdout(f'__MUSICBOT_EVENT__/pp:mp3_encode:{self.encode_ms}')
        return [self.source], info
