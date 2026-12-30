import os
from contextlib import suppress

from yt_dlp.postprocessor.ffmpeg import FFmpegPostProcessor
from yt_dlp.utils import PostProcessingError, int_or_none, prepend_extension, replace_extension


class MusicBotMP3BitratePP(FFmpegPostProcessor):
    def __init__(self, downloader=None, bitrate=None, timing=None):
        super().__init__(downloader)
        self.bitrate = int(bitrate)
        if timing == '1':
            downloader.to_stdout('__MUSICBOT_EVENT__/ready')

    def _probe_audio(self, path):
        try:
            probe = self.get_metadata_object(path, [
                '-select_streams', 'a:0', '-show_entries',
                'stream=codec_name,bit_rate,sample_rate:format=format_name',
            ])
            return probe['format']['format_name'], probe['streams'][0]
        except (ValueError, KeyError, IndexError, OSError):
            raise PostProcessingError('Could not verify the audio stream') from None

    def _matches_bitrate(self, stream):
        return stream.get('codec_name') == 'mp3' and int_or_none(stream.get('bit_rate')) == self.bitrate * 1000

    def verify_output(self, container, stream):
        if container != 'mp3' or not self._matches_bitrate(stream):
            raise PostProcessingError(f'Could not verify MP3 at {self.bitrate} kbps')

    def run(self, info):
        source = info['filepath']
        destination = replace_extension(source, 'mp3', info['ext'])
        container, stream = self._probe_audio(source)
        matches = self._matches_bitrate(stream)
        if matches and container == 'mp3' and source == destination:
            return [], info

        opts = ['-map', '0:a:0']
        if container == 'mp3':
            opts += ['-map', '0:v?', '-c:v', 'copy']  # Preserve attached cover art.
        if matches:
            opts += ['-c:a', 'copy']
        else:
            opts += ['-c:a', 'libmp3lame', '-b:a', f'{self.bitrate}k']
            # Lower MPEG sample rates cap 320 kbps at 160 and 128 kbps at 64.
            min_rate = 32000 if self.bitrate == 320 else 16000
            if (int_or_none(stream.get('sample_rate')) or 0) < min_rate:
                opts += ['-ar', str(min_rate)]

        temp = prepend_extension(destination, 'bitrate')
        try:
            self.run_ffmpeg(source, temp, opts)
            self.verify_output(*self._probe_audio(temp))
            os.replace(temp, destination)
        finally:
            with suppress(FileNotFoundError):
                os.remove(temp)
        info.update(filepath=destination, ext='mp3')
        return ([source] if source != destination else []), info
