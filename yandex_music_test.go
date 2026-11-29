package main

import (
	"os"
	"strings"
	"testing"
)

func TestYandexMusicCookiesRequireYandexSession(t *testing.T) {
	tempDir := t.TempDir()
	cookiesFile := tempDir + "/yandex-cookies.txt"
	rows := []string{
		"# Netscape HTTP Cookie File",
		".yandex.ru	TRUE	/	TRUE	2147483647	Session_id	value",
		".youtube.com	TRUE	/	TRUE	2147483647	SID	other",
	}
	if err := os.WriteFile(cookiesFile, []byte(strings.Join(rows, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d := &downloader{downloadDir: tempDir, yandexCookiesFile: cookiesFile}
	path, cleanup, err := d.yandexMusicCookies()
	if err != nil {
		t.Fatalf("valid Yandex session: %v", err)
	}
	t.Cleanup(cleanup)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "Session_id") || strings.Contains(string(data), "youtube.com") {
		t.Fatalf("Yandex cookie snapshot contains unexpected domains: %q", string(data))
	}

	filtered := "# Netscape HTTP Cookie File\n.yandex.ru\tTRUE\t/\tTRUE\t2147483647\tfoo\tvalue\n"
	if err := os.WriteFile(cookiesFile, []byte(filtered), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.yandexMusicCookies(); err == nil {
		t.Fatal("missing Session_id must be rejected")
	}

	if !yandexMusicArgsTarget([]string{"--", "https://music.yandex.ru/album/1/track/2"}) {
		t.Fatal("Yandex URL must be recognised")
	}
	if yandexMusicArgsTarget([]string{"--", "https://www.youtube.com/watch?v=abc"}) {
		t.Fatal("YouTube URLs must not select the Yandex downloader")
	}
}
