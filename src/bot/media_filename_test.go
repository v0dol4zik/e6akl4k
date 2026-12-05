package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDownloadFileName(t *testing.T) {
	for _, test := range []struct {
		name   string
		result downloadResult
		want   string
	}{
		{
			name: "YouTube metadata",
			result: downloadResult{
				FilePath: "/tmp/000001_dQw4w9WgXcQ.mp3",
				Artist:   "Rick Astley", Title: "Never Gonna Give You Up",
			},
			want: "Rick Astley - Never Gonna Give You Up.mp3",
		},
		{
			name: "unsafe path characters",
			result: downloadResult{
				FilePath: "/tmp/000001_id.mp3", Artist: "AC/DC", Title: "Back/In Black: Live?",
			},
			want: "AC_DC - Back_In Black_ Live_.mp3",
		},
		{
			name:   "metadata fallback",
			result: downloadResult{FilePath: "/tmp/000001_id.mp3"},
			want:   "000001_id.mp3",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := downloadFileName(test.result); got != test.want {
				t.Fatalf("downloadFileName()=%q, want %q", got, test.want)
			}
		})
	}

	long := downloadFileName(downloadResult{
		FilePath: "/tmp/id.flac", Artist: strings.Repeat("Исполнитель ", 20), Title: strings.Repeat("Название ", 20),
	})
	if len([]rune(long)) > maxDownloadFileNameRunes || !strings.HasSuffix(long, ".flac") {
		t.Fatalf("long filename lost its extension or exceeded the limit: %q", long)
	}
}

func TestUploadFileForResultUsesMetadataName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "000001_id.mp3")
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := uploadFileForResult(downloadResult{
		FilePath: path, Artist: "Artist", Title: "Track",
	}, nil)
	name, reader, err := file.UploadData()
	if err != nil {
		t.Fatal(err)
	}
	if name != "Artist - Track.mp3" {
		t.Fatalf("multipart filename=%q", name)
	}
	data, err := io.ReadAll(reader)
	if err != nil || string(data) != "audio" {
		t.Fatalf("upload content=%q, err=%v", data, err)
	}
}
