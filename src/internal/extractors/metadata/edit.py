"""Edit only the requested tags in the bot's private working copy."""
import json
import resource
import sys

import mutagen
from mutagen.easymp4 import EasyMP4
from mutagen.flac import FLAC
from mutagen.mp3 import EasyMP3
from mutagen.oggopus import OggOpus
from mutagen.oggvorbis import OggVorbis


FORMATS = {EasyMP3: "mp3", EasyMP4: "m4a", FLAC: "flac", OggOpus: "ogg", OggVorbis: "ogg"}


def edit(path, changes):
    track = mutagen.File(path, options=list(FORMATS))
    # The private copy has no user-controlled extension. Mutagen's MP3
    # detector relies on that extension when there is no ID3 header.
    if track is None:
        track = EasyMP3(path)
    if isinstance(track, EasyMP3) and track.info.layer != 3:
        raise ValueError("not MPEG layer III")
    if track.info.length <= 0:
        raise ValueError("unsupported audio")
    for key in ("title", "artist", "album"):
        if changes.get(key):
            track[key] = [changes[key]]
    track.save()
    saved = type(track)(path)
    tags = {key: (saved.get(key) or [""])[0] for key in ("title", "artist", "album")}
    if any(value and tags[key] != value for key, value in changes.items()):
        raise ValueError("tag verification failed")
    return dict(format=FORMATS[type(track)], title=tags["title"][:200], artist=tags["artist"][:200])


if __name__ == "__main__":
    resource.setrlimit(resource.RLIMIT_AS, (256 << 20, 256 << 20))
    print(json.dumps(edit(sys.argv[1], json.load(sys.stdin))))
