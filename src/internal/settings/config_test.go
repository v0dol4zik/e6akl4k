package settings

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadConfigParsesAndBoundsEnvironment(t *testing.T) {
	keys := []string{"BOT_TOKEN", "CACHE_CHAT_ID", "INLINE_CACHE_CHAT_ID", "ERROR_CHAT_ID", "DOWNLOAD_WORKERS", "DOWNLOAD_QUEUE_SIZE", "YTDLP_SLEEP_REQUESTS", "YTDLP_CONCURRENT_FRAGMENTS", "RATE_WINDOW", "ADMIN_IDS", "MAX_FILE_SIZE", "TELEGRAM_API_URL", "XDG_DATA_HOME"}
	for _, key := range keys {
		key := key
		old, ok := os.LookupEnv(key)
		t.Cleanup(func() {
			if ok {
				_ = os.Setenv(key, old)
			} else {
				_ = os.Unsetenv(key)
			}
		})
		_ = os.Unsetenv(key)
	}
	_ = os.Setenv("BOT_TOKEN", "token")
	_ = os.Setenv("CACHE_CHAT_ID", "-1001")
	_ = os.Setenv("ERROR_CHAT_ID", "-1002")
	_ = os.Setenv("DOWNLOAD_WORKERS", "4")
	_ = os.Setenv("YTDLP_SLEEP_REQUESTS", "2")
	_ = os.Setenv("YTDLP_CONCURRENT_FRAGMENTS", "6")
	_ = os.Setenv("RATE_WINDOW", "2m")
	_ = os.Setenv("ADMIN_IDS", "10, 20")
	_ = os.Setenv("MAX_FILE_SIZE", "52428800")
	_ = os.Setenv("XDG_DATA_HOME", t.TempDir())
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CacheChatID != -1001 || cfg.ErrorChatID != -1002 || cfg.DownloadWorkers != 4 || cfg.YTDLPSleepRequests != 2 || cfg.YTDLPFragments != 6 || cfg.RateWindow != 2*time.Minute || !cfg.AdminIDs[10] || !cfg.AdminIDs[20] {
		t.Fatalf("config=%#v", cfg)
	}
	if cfg.MaxFileSize != MaxFileSize {
		t.Fatalf("unbounded file size=%d", cfg.MaxFileSize)
	}
	if cfg.DownloadQueueSize != 0 {
		t.Fatalf("download queue size=%d, want no waiting queue", cfg.DownloadQueueSize)
	}
}

func TestLoadConfigRejectsInvalidEnvironment(t *testing.T) {
	oldToken, tokenOK := os.LookupEnv("BOT_TOKEN")
	oldWorkers, workersOK := os.LookupEnv("DOWNLOAD_WORKERS")
	t.Cleanup(func() {
		if tokenOK {
			_ = os.Setenv("BOT_TOKEN", oldToken)
		} else {
			_ = os.Unsetenv("BOT_TOKEN")
		}
		if workersOK {
			_ = os.Setenv("DOWNLOAD_WORKERS", oldWorkers)
		} else {
			_ = os.Unsetenv("DOWNLOAD_WORKERS")
		}
	})
	_ = os.Setenv("BOT_TOKEN", "token")
	_ = os.Setenv("DOWNLOAD_WORKERS", "many")
	if _, err := Load(); err == nil {
		t.Fatal("invalid DOWNLOAD_WORKERS was silently accepted")
	}
}

func TestLoadConfigBackgroundIntervals(t *testing.T) {
	t.Setenv("BOT_TOKEN", "token")
	for _, test := range []struct {
		name, cookie, digest, invalid string
		wantCookie, wantDigest        time.Duration
	}{
		{"defaults", "", "", "", 3 * time.Hour, 24 * time.Hour},
		{"cookie checks disabled", "0", "", "", 0, 24 * time.Hour},
		{"error digest disabled", "", "0", "", 3 * time.Hour, 0},
		{"both disabled with units", " 0s ", "0h", "", 0, 0},
		{"positive intervals", "45m", "2h", "", 45 * time.Minute, 2 * time.Hour},
		{"negative cookie interval", "-1s", "", "COOKIE_CHECK_INTERVAL", 0, 0},
		{"negative digest interval", "", "-1h", "ERROR_DIGEST_INTERVAL", 0, 0},
		{"negative interval rounded to zero", "-0.1ns", "", "COOKIE_CHECK_INTERVAL", 0, 0},
		{"malformed cookie interval", "soon", "", "COOKIE_CHECK_INTERVAL", 0, 0},
		{"malformed digest interval", "", "24", "ERROR_DIGEST_INTERVAL", 0, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("COOKIE_CHECK_INTERVAL", test.cookie)
			t.Setenv("ERROR_DIGEST_INTERVAL", test.digest)
			cfg, err := Load()
			if test.invalid != "" {
				if err == nil || !strings.Contains(err.Error(), test.invalid) {
					t.Fatalf("expected an error for %s, got %v", test.invalid, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.CookieCheckInterval != test.wantCookie || cfg.ErrorDigestInterval != test.wantDigest {
				t.Fatalf("cookie interval=%v, digest interval=%v; want %v and %v", cfg.CookieCheckInterval, cfg.ErrorDigestInterval, test.wantCookie, test.wantDigest)
			}
		})
	}
}

func TestLoadConfigOtherDurationsRejectZero(t *testing.T) {
	t.Setenv("BOT_TOKEN", "token")
	for _, key := range []string{"RATE_WINDOW", "CACHE_TTL", "SHUTDOWN_TIMEOUT", "DISK_CHECK_INTERVAL"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "0")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("%s=0 must be rejected, got %v", key, err)
			}
		})
	}
}

func TestLoadConfigShazamPython(t *testing.T) {
	t.Setenv("BOT_TOKEN", "token")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("SHAZAM_PYTHON", "")
	cfg, err := Load()
	if err != nil || cfg.ShazamPython != "python3" {
		t.Fatalf("Shazam default: Python=%q err=%v", cfg.ShazamPython, err)
	}
	t.Setenv("SHAZAM_PYTHON", " /opt/shazam/bin/python ")
	cfg, err = Load()
	if err != nil || cfg.ShazamPython != "/opt/shazam/bin/python" {
		t.Fatalf("Shazam environment: Python=%q err=%v", cfg.ShazamPython, err)
	}
}

func TestLoadConfigTelegramFileDir(t *testing.T) {
	t.Setenv("BOT_TOKEN", "token")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("TELEGRAM_FILE_DIR", "")
	cfg, err := Load()
	if err != nil || cfg.TelegramFileDir != "" {
		t.Fatalf("local files default=%q err=%v", cfg.TelegramFileDir, err)
	}
	directory := t.TempDir()
	t.Setenv("TELEGRAM_FILE_DIR", " "+directory+" ")
	cfg, err = Load()
	if err != nil || cfg.TelegramFileDir != directory {
		t.Fatalf("local files directory=%q err=%v", cfg.TelegramFileDir, err)
	}
	t.Setenv("TELEGRAM_FILE_DIR", "relative/path")
	if _, err := Load(); err == nil {
		t.Fatal("relative local Bot API directory accepted")
	}
}

func TestLoadConfigRequiresToken(t *testing.T) {
	old, ok := os.LookupEnv("BOT_TOKEN")
	_ = os.Unsetenv("BOT_TOKEN")
	defer func() {
		if ok {
			_ = os.Setenv("BOT_TOKEN", old)
		}
	}()
	if _, err := Load(); err == nil {
		t.Fatal("missing token accepted")
	}
}

func TestLoadConfigYouTubeClients(t *testing.T) {
	t.Setenv("BOT_TOKEN", "token")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("YTDLP_YOUTUBE_CLIENTS", "")
	t.Setenv("YTDLP_YOUTUBE_COOKIE_CLIENTS", "")
	cfg, err := Load()
	if err != nil || cfg.YTDLPYouTubeClients != "tv_simply" || cfg.YTDLPYouTubeCookieClients != "mweb" {
		t.Fatalf("defaults: %q %q %v", cfg.YTDLPYouTubeClients, cfg.YTDLPYouTubeCookieClients, err)
	}
	t.Setenv("YTDLP_YOUTUBE_CLIENTS", " TV_Simply, web ")
	t.Setenv("YTDLP_YOUTUBE_COOKIE_CLIENTS", "default,-web_safari")
	if cfg, err = Load(); err != nil || cfg.YTDLPYouTubeClients != "tv_simply,web" || cfg.YTDLPYouTubeCookieClients != "default,-web_safari" {
		t.Fatalf("custom: %q %q %v", cfg.YTDLPYouTubeClients, cfg.YTDLPYouTubeCookieClients, err)
	}
	for _, value := range []string{"web;youtube:skip=dash", "web,,tv", "-", "web=1"} {
		t.Setenv("YTDLP_YOUTUBE_CLIENTS", value)
		if _, err := Load(); err == nil {
			t.Errorf("YTDLP_YOUTUBE_CLIENTS=%q must be rejected", value)
		}
	}
}

func TestLoadConfigYandexProxy(t *testing.T) {
	t.Setenv("BOT_TOKEN", "token")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("YANDEX_PROXY", " socks5h://yandex-relay:1080 ")
	cfg, err := Load()
	if err != nil || cfg.YandexProxy == nil || cfg.YandexProxy.String() != "socks5h://yandex-relay:1080" {
		t.Fatalf("proxy=%v err=%v", cfg.YandexProxy, err)
	}
	for _, value := range []string{"yandex-relay:1080", "ftp://relay:21", "socks5://", "http://relay:8080/path", "socks5://user:secret@relay:1080?x=1"} {
		t.Setenv("YANDEX_PROXY", value)
		if _, err := Load(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("YANDEX_PROXY=%q err=%v", value, err)
		}
	}
}

func TestLoadConfigVKProxy(t *testing.T) {
	t.Setenv("BOT_TOKEN", "token")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("VK_PROXY", " socks5h://vk-relay:1080 ")
	cfg, err := Load()
	if err != nil || cfg.VKProxy == nil || cfg.VKProxy.String() != "socks5h://vk-relay:1080" {
		t.Fatalf("proxy=%v err=%v", cfg.VKProxy, err)
	}
}

func TestLoadConfigTelegramAPIURL(t *testing.T) {
	t.Setenv("BOT_TOKEN", "token")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("TELEGRAM_API_URL", "")
	t.Setenv("MAX_FILE_SIZE", "524288000")
	if _, err := Load(); err == nil {
		t.Fatal("the cloud Bot API must not accept files over 50 MB")
	}

	t.Setenv("TELEGRAM_API_URL", " http://telegram-bot-api:8081/ ")
	cfg, err := Load()
	if err != nil || cfg.TelegramAPIURL != "http://telegram-bot-api:8081" || cfg.MaxFileSize != 524288000 {
		t.Fatalf("url=%q size=%d err=%v", cfg.TelegramAPIURL, cfg.MaxFileSize, err)
	}

	t.Setenv("MAX_FILE_SIZE", "")
	if cfg, err = Load(); err != nil || cfg.MaxFileSize != MaxFileSize {
		t.Fatalf("the limit stays 50 MB until MAX_FILE_SIZE is raised: size=%d err=%v", cfg.MaxFileSize, err)
	}
	t.Setenv("MAX_FILE_SIZE", "2097152001")
	if _, err := Load(); err == nil {
		t.Fatal("MAX_FILE_SIZE over the local server limit was accepted")
	}

	t.Setenv("MAX_FILE_SIZE", "")
	for _, value := range []string{"telegram-bot-api:8081", "ftp://telegram-bot-api", "http://", "http://telegram-bot-api:8081/bot", "http://user:secret@telegram-bot-api:8081", "http://telegram-bot-api:8081?x=1", "http://telegram-bot-api:8081/#x"} {
		t.Setenv("TELEGRAM_API_URL", value)
		if _, err := Load(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("TELEGRAM_API_URL=%q err=%v", value, err)
		}
	}
}

func TestLoadConfigPOTProviderURL(t *testing.T) {
	t.Setenv("BOT_TOKEN", "token")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("YTDLP_POT_PROVIDER_URL", "")
	if cfg, err := Load(); err != nil || cfg.YTDLPPOTProviderURL != "" {
		t.Fatalf("the provider is off by default: url=%q err=%v", cfg.YTDLPPOTProviderURL, err)
	}
	t.Setenv("YTDLP_POT_PROVIDER_URL", " http://bgutil-pot:4416/ ")
	if cfg, err := Load(); err != nil || cfg.YTDLPPOTProviderURL != "http://bgutil-pot:4416" {
		t.Fatalf("url=%q err=%v", cfg.YTDLPPOTProviderURL, err)
	}
	for _, value := range []string{"bgutil-pot:4416", "socks5://bgutil-pot:4416", "http://bgutil-pot:4416/get_pot", "http://user:secret@bgutil-pot:4416", "http://bgutil-pot:4416,x", "http://bgutil-pot:4416;youtube:x"} {
		t.Setenv("YTDLP_POT_PROVIDER_URL", value)
		if _, err := Load(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("YTDLP_POT_PROVIDER_URL=%q err=%v", value, err)
		}
	}
}

func TestErrorReportDM(t *testing.T) {
	t.Setenv("BOT_TOKEN", "test")
	for input, want := range map[string]string{"": "spikes", "spikes": "spikes", "ALL": "all", "off": "off", "invalid": ""} {
		t.Setenv("ERROR_REPORT_DM", input)
		cfg, err := Load()
		if (err != nil) != (want == "") || cfg.ErrorReportDM != want {
			t.Fatalf("%q: mode=%q err=%v", input, cfg.ErrorReportDM, err)
		}
	}
}

func TestYouTubeMP3StreamSwitch(t *testing.T) {
	t.Setenv("BOT_TOKEN", "test")
	for _, tc := range []struct {
		value          string
		enabled, valid bool
	}{
		{"", true, true}, {"false", false, true}, {"true", true, true}, {"bad", false, false},
	} {
		t.Setenv("YOUTUBE_MP3_STREAM", tc.value)
		cfg, err := Load()
		if (err == nil) != tc.valid || cfg.YouTubeMP3Stream != tc.enabled {
			t.Fatalf("%q: enabled=%v err=%v", tc.value, cfg.YouTubeMP3Stream, err)
		}
	}
}

func TestYouTubeMP3SplitSwitch(t *testing.T) {
	t.Setenv("BOT_TOKEN", "test")
	for _, tc := range []struct {
		value          string
		enabled, valid bool
	}{
		{"", true, true}, {"false", false, true}, {"true", true, true}, {"bad", false, false},
	} {
		t.Setenv("YOUTUBE_MP3_SPLIT", tc.value)
		cfg, err := Load()
		if (err == nil) != tc.valid || cfg.YouTubeMP3Split != tc.enabled {
			t.Fatalf("%q: enabled=%v err=%v", tc.value, cfg.YouTubeMP3Split, err)
		}
	}
}

func TestShortPlaylistStreamOptIn(t *testing.T) {
	t.Setenv("BOT_TOKEN", "test")
	for _, value := range []string{"", "true", "false", "invalid"} {
		t.Setenv("SHORT_PLAYLIST_STREAM", value)
		cfg, err := Load()
		if (err != nil) != (value == "invalid") || cfg.ShortPlaylistStream != (value == "true") {
			t.Fatalf("%q: enabled=%v err=%v", value, cfg.ShortPlaylistStream, err)
		}
	}
}

func TestPrivateAndLocalCachesOptIn(t *testing.T) {
	t.Setenv("BOT_TOKEN", "test")
	for _, name := range []string{"LOCAL_ZIP_CACHE", "ALBUM_ZIP_CACHE", "HISTORY_SEARCH"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("LOCAL_ZIP_CACHE", "")
			t.Setenv("ALBUM_ZIP_CACHE", "")
			t.Setenv("HISTORY_SEARCH", "")
			for _, value := range []string{"", "true", "false", "invalid"} {
				t.Setenv(name, value)
				cfg, err := Load()
				if (err != nil) != (value == "invalid") || cfg.HistorySearch != (name == "HISTORY_SEARCH" && value == "true") ||
					cfg.AlbumZIPCache != (name == "ALBUM_ZIP_CACHE" && value == "true") ||
					cfg.LocalZIPCache != (name == "LOCAL_ZIP_CACHE" && value == "true") {
					t.Fatalf("%s=%q: history=%t zip=%t album=%t err=%v", name, value, cfg.HistorySearch, cfg.LocalZIPCache, cfg.AlbumZIPCache, err)
				}
			}
		})
	}
}
