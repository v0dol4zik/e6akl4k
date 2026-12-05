package locale

import (
	"strings"
	"testing"
	"unicode"
)

func TestTranslationsCoverEveryLanguage(t *testing.T) {
	for key, translations := range texts {
		for _, lang := range Order {
			if strings.TrimSpace(translations[lang]) == "" {
				t.Errorf("translation %q is missing language %q", key, lang)
			}
		}
	}
}

func TestTranslationsUseLowercaseStyle(t *testing.T) {
	protected := []string{
		"AAC", "Apple", "Audiomack", "Bandcamp", "Daft", "Deezer", "FLAC", "M4A",
		"Mixcloud", "MP3", "Newgrounds", "OGG", "SoundCloud", "Spotify", "Tidal", "VK", "Yandex",
		"Telegram", "YouTube", "ZIP",
	}
	check := func(key, lang, value string) {
		t.Helper()
		plain := stripHTMLTags(value)
		segments := strings.FieldsFunc(plain, func(r rune) bool {
			return r == '\n' || r == '.' || r == '!' || r == '?' || r == '…' || r == ':'
		})
		for _, segment := range segments {
			segment = strings.TrimSpace(segment)
			for i, r := range segment {
				if !unicode.IsLetter(r) {
					continue
				}
				rest := segment[i:]
				allowed := false
				for _, prefix := range protected {
					if strings.HasPrefix(rest, prefix) {
						allowed = true
						break
					}
				}
				if !unicode.IsLower(r) && !allowed {
					t.Errorf("%s/%s starts a text segment with uppercase: %q", key, lang, segment)
				}
				break
			}
		}
	}

	for key, translations := range texts {
		for _, lang := range Order {
			check(key, lang, translations[lang])
		}
	}
	check("choose_language", "ru+en", ChooseLanguageText)
}

func stripHTMLTags(value string) string {
	var result strings.Builder
	inTag := false
	for _, r := range value {
		switch r {
		case '<':
			inTag = true
		case '>':
			inTag = false
		default:
			if !inTag {
				result.WriteRune(r)
			}
		}
	}
	return result.String()
}
