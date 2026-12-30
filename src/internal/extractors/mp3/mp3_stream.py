"""Overlap a single WebM/Opus transfer with MP3 encoding."""

import hashlib
import math
import os
import subprocess
import threading
import time
from contextlib import ExitStack, suppress
from functools import partial
from http.client import HTTPResponse
from weakref import proxy

from yt_dlp.postprocessor import (
    EmbedThumbnailPP, FFmpegExtractAudioPP, FFmpegMetadataPP, FFmpegPostProcessor,
    FFmpegThumbnailsConvertorPP, PostProcessor,
)
from yt_dlp.utils import PostProcessingError, prepend_extension, replace_extension


class MusicBotMP3StreamPP(FFmpegPostProcessor):
    """Single YouTube MP3. Fall back to the completed source on failure."""

    def __init__(self, downloader, split=None, bitrate=None):
        super().__init__(downloader)
        self.split = split == '1'
        self.worker = None
        self.done = threading.Event()
        self.aborted = False
        self.digest = None
        self.overlap = 0
        self.pp_start = {}
        downloader.add_postprocessor_hook(self._postprocess)
        self.fixed = None
        if bitrate is not None:
            from .mp3_bitrate import MusicBotMP3BitratePP
            self.fixed = MusicBotMP3BitratePP(downloader, bitrate)
            self._dl = downloader.dl
            downloader.dl = self._download
        downloader.add_progress_hook(self._progress)
        downloader.add_close_hook(self._discard)
        downloader.params['final_ext'] = 'mp3'
        self.cover = _PrepareCoverPP(downloader)
        downloader.add_post_processor(self.cover, when='before_dl')
        downloader.add_close_hook(self.cover.close)
        # Single YouTube downloads only. Construction precedes extraction.
        downloader.to_stdout('__MUSICBOT_EVENT__/ready')

    # yt-dlp runs ThumbnailsConvertor in before_dl, not after transfer.
    # Stick to a closed set of names. Never print the hook's info_dict.
    _stages = {
        'ThumbnailsConvertor': 'cover_convert',
        'ExtractAudio': 'audio_extract',
        'MusicBotMP3Bitrate': 'audio_extract',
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

    def _download(self, name, info, subtitle=False, test=False):
        if subtitle or test or not _is_opus_track(info) or info.get('protocol') not in ('http', 'https'):
            return self._dl(name, info, subtitle=subtitle, test=test)
        ydl = self._downloader
        urlopen = ydl.urlopen
        fixed = ydl.params.get('noresizebuffer', False)

        def open_media(request):
            response = urlopen(request)
            # Keep yt-dlp's adapter in charge of errors and cleanup, including
            # range retries. Other HTTP backends keep the fixed 1 KiB buffer.
            body = getattr(response, 'fp', None)
            adaptive = type(body) is HTTPResponse
            if adaptive:
                # The response owns the callback. Avoid keeping its socket alive.
                body.read = partial(_read_block, proxy(body))
            ydl.params['noresizebuffer'] = not adaptive
            return response

        ydl.urlopen = open_media
        try:
            return self._dl(name, info)
        finally:
            ydl.urlopen = urlopen
            ydl.params['noresizebuffer'] = fixed

    def _progress(self, event):
        if self.worker is not None:
            if event['status'] == 'finished' and event.get('filename') == self.source:
                self.overlap = time.monotonic() - self.started
                self.done.set()
            return
        info = event.get('info_dict') or {}
        if (event['status'] != 'downloading' or not _is_opus_track(info)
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
                ff = [self.executable or 'ffmpeg', '-nostdin', '-y', '-v', 'error', '-xerror',
                      '-protocol_whitelist', 'pipe', '-f']
                source = [*ff, 'matroska', '-i', 'pipe:0', '-map', '0:a:0', '-vn']
                quality = ['-b:a', f'{self.fixed.bitrate}k'] if self.fixed else ['-q:a', '0']
                mp3 = ['-c:a', 'libmp3lame', *quality, '-abort_on', 'empty_output',
                       '-f', 'mp3', 'file:' + self.temp]
                # glibc selects the private v3 library only on compatible CPUs.
                # No effect on probing, other formats or the file-based retry.
                env = None
                if os.path.isdir('/opt/musicbot-lame/glibc-hwcaps'):
                    env = os.environ.copy()
                    env['LD_LIBRARY_PATH'] = '/opt/musicbot-lame' + (
                        ':' + env['LD_LIBRARY_PATH'] if env.get('LD_LIBRARY_PATH') else '')
                with ExitStack() as stack:
                    def spawn(command, stdin, stdout, env=None):
                        return stack.enter_context(subprocess.Popen(
                            command, stdin=stdin, stdout=stdout, stderr=subprocess.DEVNULL, env=env))

                    if self.split:
                        # Self-describing float PCM: do not infer channels or rate
                        # from provider hints. No PCM file, segmenting or splicing.
                        feeder = spawn([*source, '-c:a', 'pcm_f32le', '-f', 'nut', 'pipe:1'],
                                       subprocess.PIPE, subprocess.PIPE)
                        with feeder.stdout:
                            encoder = spawn([*ff, 'nut', '-i', 'pipe:0', *mp3],
                                            feeder.stdout, subprocess.DEVNULL, env)
                    else:
                        feeder = encoder = spawn(source + mp3, subprocess.PIPE, subprocess.DEVNULL, env)
                    with feeder.stdin:
                        while True:
                            # Check before read: a final write can race with temporary EOF.
                            if self.aborted:
                                feeder.kill()
                                return
                            finished = self.done.is_set()
                            block = stream.read(65536)
                            if block:
                                feeder.stdin.write(block)
                                digest.update(block)
                            elif finished:
                                break
                            else:
                                self.done.wait(0.05)
                if feeder.returncode == encoder.returncode == 0:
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
        started = time.monotonic()
        remove, info = self._finish_encode(info)
        self._timing('mp3_finish', started)
        if not remove:
            encoder = self.fixed or FFmpegExtractAudioPP(
                self._downloader, preferredcodec='mp3', preferredquality='0')
            info = self._downloader.run_pp(encoder, info)
        elif self.fixed and not self.get_param('keepvideo'):
            # Match file-based conversion's disk peak. The verified MP3 and
            # its tagged copy can now share the space reserved for two files.
            self._delete_downloaded_files(*remove, info=info)
            remove = []
        info = self.cover.finish(info)
        metadata = FFmpegMetadataPP(self._downloader)
        started = time.monotonic()
        cover = self._mux(info, metadata)
        if cover:
            self._timing('tags_cover', started)
            return [*remove, cover], info
        info = self._downloader.run_pp(metadata, info)
        info = self._downloader.run_pp(EmbedThumbnailPP(self._downloader), info)
        return remove, info

    def _timing(self, name, started):
        ms = int((time.monotonic() - started) * 1000)
        self._downloader.to_stdout(f'__MUSICBOT_EVENT__/pp:{name}:{ms}')

    def _mux(self, info, metadata):
        # Preserve yt-dlp's mappings, including track/artist overrides. Chapters
        # require a separate ffmetadata input; leave those to the stock chain.
        covers = _cover_files(info)
        if (info['ext'] != 'mp3' or info.get('chapters') or len(covers) != 1
                or not covers[0].lower().endswith(('.jpg', '.jpeg'))):
            return None
        audio, cover = info['filepath'], covers[0]
        temp = prepend_extension(audio, 'artwork')
        try:
            opts = ['-map', '0:a:0', '-map', '1:v:0', '-c', 'copy', '-id3v2_version', '3']
            for option in metadata._get_metadata_opts(info):
                opts.extend(option)
            opts.extend(['-metadata:s:v', 'title=Album cover', '-metadata:s:v', 'comment=Cover (front)'])
            self.run_ffmpeg_multiple_files([audio, cover], temp, opts)
            os.replace(temp, audio)
            return cover
        except (PostProcessingError, OSError, AttributeError, TypeError, ValueError):
            return None
        finally:
            with suppress(OSError):
                os.remove(temp)

    def _finish_encode(self, info):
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
            if self.fixed:
                self.fixed.verify_output(probe['format']['format_name'], probe['streams'][0])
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
        if self.split:
            self._downloader.to_stdout('__MUSICBOT_EVENT__/split')
        self._downloader.to_stdout(f'__MUSICBOT_EVENT__/pp:mp3_encode:{self.encode_ms}')
        return [self.source], info


def _is_opus_track(info):
    return (info.get('extractor') == 'youtube' and info.get('ext') == 'webm'
            and info.get('acodec') == 'opus' and info.get('vcodec') == 'none' and not info.get('is_live'))


def _read_block(body, amt=None):
    # Keep the first block intact. HttpFD sizes the next request from the
    # bytes returned. read1 can report a slow link without filling a block.
    if amt is None or amt <= 1024:
        return HTTPResponse.read(body, amt)
    return body.read1(min(amt, 16 * 1024))


def _cover_files(info):
    return [t['filepath'] for t in info.get('thumbnails') or [] if t.get('filepath')]


class _PrepareCoverPP(PostProcessor):
    """Speculate only on a downloaded WebP. Never alter the site's wait."""

    def __init__(self, downloader):
        super().__init__(downloader)
        self.converter = FFmpegThumbnailsConvertorPP(downloader, format='jpg')
        self.worker = self.converted = None

    def run(self, info):
        files = _cover_files(info)
        at = info.get('available_at')
        if (len(files) == 1 and files[0].lower().endswith('.webp')
                and isinstance(at, (int, float)) and at > int(time.time())):
            self.original = files[0]
            self.worker = threading.Thread(target=self._convert, daemon=True)
            try:
                self.worker.start()
                return [], info
            except RuntimeError:
                self.worker = None
        return self.converter.run(info)

    def _convert(self):
        # Do not mutate yt-dlp's info dict or move/delete files from this thread.
        started = time.monotonic()
        with suppress(PostProcessingError, OSError):
            self.converted = self.converter.convert_thumbnail(self.original, 'jpg')
            self.ms = int((time.monotonic() - started) * 1000)

    def close(self):
        if self.worker is not None:
            self.worker.join()
            self.worker = None

    def finish(self, info):
        if self.worker is None:
            return info
        self.close()
        if not self.converted:
            return self._downloader.run_pp(self.converter, info)
        for thumb in info.get('thumbnails') or []:
            if thumb.get('filepath') == self.original:
                thumb['filepath'] = self.converted
                self._delete_downloaded_files(self.original, info=info)
                self._downloader.to_stdout(f'__MUSICBOT_EVENT__/pp:cover_async:{self.ms}')
                break
        return info
