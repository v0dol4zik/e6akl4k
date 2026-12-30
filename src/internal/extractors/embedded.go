// Package extractors contains the Python payloads shipped inside the bot.
package extractors

import _ "embed"

//go:embed vk/vk_music_extractor.py
var VK []byte

//go:embed yandex/yandex_music_v2.py
var Yandex []byte

//go:embed newgrounds/newgrounds_extractor.py
var Newgrounds []byte

//go:embed mp3/mp3_bitrate.py
var MP3Bitrate []byte

//go:embed mp3/mp3_stream.py
var MP3Stream []byte

//go:embed shazam/shazam_recognize.py
var Shazam string

//go:embed metadata/edit.py
var EditTags string

//go:embed mp3/youtube_profile.py
var YouTubeProfile []byte
