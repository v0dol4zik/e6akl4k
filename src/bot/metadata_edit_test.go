package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func editCommand(text string, source *tg.Message) *tg.Message {
	m := batchMessage(text)
	m.Entities = []tg.MessageEntity{{Type: "bot_command", Length: 5}}
	m.ReplyToMessage = source
	return m
}

func tagTool(t *testing.T, bin string, args ...string) []byte {
	t.Helper()
	b, err := exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v %s", bin, err, b)
	}
	return b
}

func TestEditRewritesUploadedTags(t *testing.T) {
	if exec.Command("python3", "-I", "-c", "import mutagen").Run() != nil {
		t.Skip("requires Python mutagen")
	}
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip("requires " + bin)
		}
	}
	for _, tc := range []struct {
		ext, codec string
		guided     bool
	}{
		{"mp3", "libmp3lame", false}, {"m4a", "aac", true}, {"flac", "flac", false}, {"ogg", "libvorbis", true},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			a.cfg.TelegramAPIURL = "http://telegram-bot-api:8081"
			a.cfg.TelegramFileDir = t.TempDir()
			a.disk = newDiskBudget(func() (int64, error) { return 1 << 30, nil }, 1<<20)
			dir := filepath.Join(a.cfg.TelegramFileDir, a.bot.Token)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			input := filepath.Join(dir, "Renamed."+tc.ext)
			tagTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=0.25", "-c:a", tc.codec, "-metadata", "title=Old", "-metadata", "artist=Artist", "-metadata", "album=Collection", "-metadata", "genre=Test", input)
			original := mustReadFile(t, input)
			output := filepath.Join(t.TempDir(), "received."+tc.ext)
			var name, title, artist string
			var prompts int
			a.bot.Client = handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch method := filepath.Base(r.URL.Path); method {
				case "sendMessage":
					if strings.Contains(r.FormValue("reply_markup"), "force_reply") {
						prompts++
					}
					fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"chat":{"id":10,"type":"private"}}}`, 100+prompts)
				case "getFile":
					if r.FormValue("file_id") != "source" {
						t.Error("wrong file")
					}
					fmt.Fprintf(w, `{"ok":true,"result":{"file_path":%q,"file_size":%d}}`, input, len(original))
				case "sendAudio", "sendDocument":
					if active, _, _ := a.downloads.Snapshot(); active != 0 {
						t.Error("edit still holds a download slot while uploading")
					}
					if active, _, capacity := a.editUploads.Snapshot(); active != 1 || capacity != a.cfg.DownloadWorkers {
						t.Errorf("upload capacity %d, active %d", capacity, active)
					}
					a.disk.mu.Lock()
					leased := a.disk.active
					a.disk.mu.Unlock()
					if leased != 1 {
						t.Error("upload lost its disk lease")
					}
					field := "audio"
					if tc.ext == "flac" || tc.ext == "ogg" {
						field = "document"
					}
					f, part, err := r.FormFile(field)
					if err != nil {
						t.Errorf("%s: %v", method, err)
						return
					}
					defer f.Close()
					name, title, artist = part.Filename, r.FormValue("title"), r.FormValue("performer")
					data, err := io.ReadAll(f)
					if err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(output, data, 0600); err != nil {
						t.Error(err)
					}
					fmt.Fprint(w, `{"ok":true,"result":{"message_id":11}}`)
				default:
					fmt.Fprint(w, `{"ok":true,"result":true}`)
				}
			})}
			source := batchMessage("")
			source.MessageID = 42
			if tc.ext == "flac" || tc.ext == "ogg" {
				source.Document = &tg.Document{FileID: "source", FileName: filepath.Base(input), FileSize: len(original)}
			} else {
				source.Audio = &tg.Audio{FileID: "source", FileName: filepath.Base(input), Title: "Old", Performer: "Artist", FileSize: len(original)}
			}
			wantArtist, wantAlbum := "Artist", "Collection"
			if tc.guided {
				a.handleMessage(editCommand("/edit", nil))
				if prompts != 1 {
					t.Fatalf("missing audio prompt, got %d", prompts)
				}
				source.ReplyToMessage = &tg.Message{MessageID: 101, From: &a.bot.Self, Chat: source.Chat}
				a.handleMessage(source)
				if prompts != 2 {
					t.Fatalf("missing tag prompt, got %d", prompts)
				}
				msg := batchMessage("Новый трек\nSinger\nAlbum")
				msg.ReplyToMessage = &tg.Message{MessageID: 102, From: &a.bot.Self, Chat: source.Chat}
				a.handleMessage(msg)
				wantArtist, wantAlbum = "Singer", "Album"
			} else {
				a.handleMessage(editCommand("/edit Новый трек", source))
			}
			if active, waiting, _ := a.editUploads.Snapshot(); active != 0 || waiting != 0 {
				t.Fatal("upload slot leaked")
			}
			if name != wantArtist+" - Новый трек."+tc.ext {
				t.Fatalf("missing or incorrect returned file: %q", name)
			}
			if source.Audio != nil && (title != "Новый трек" || artist != wantArtist) {
				t.Fatalf("Telegram title=%q artist=%q", title, artist)
			}
			data := tagTool(t, "ffprobe", "-v", "error", "-show_entries", "format_tags:stream_tags", "-of", "json", output)
			var meta struct {
				Format  struct{ Tags map[string]string }
				Streams []struct{ Tags map[string]string }
			}
			if err := json.Unmarshal(data, &meta); err != nil {
				t.Fatal(err)
			}
			tags := meta.Format.Tags
			if tc.ext == "ogg" {
				tags = meta.Streams[0].Tags
			}
			if tags["title"] != "Новый трек" || tags["artist"] != wantArtist || tags["album"] != wantAlbum || tags["genre"] != "Test" {
				t.Fatalf("embedded tags: %v", tags)
			}
			hash := func(path string) []byte {
				return tagTool(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:a:0", "-c", "copy", "-f", "hash", "-")
			}
			if !bytes.Equal(hash(input), hash(output)) || !bytes.Equal(original, mustReadFile(t, input)) {
				t.Fatal("changed the original or encoded audio")
			}
			if files, err := os.ReadDir(a.downloader.downloadDir); err != nil || len(files) != 0 {
				t.Fatalf("left temporary files: %v %v", files, err)
			}
		})
	}
}

func TestEditUntaggedMP3(t *testing.T) {
	if exec.Command("python3", "-I", "-c", "import mutagen").Run() != nil {
		t.Skip("requires Python mutagen")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	path := filepath.Join(t.TempDir(), "track")
	tagTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anullsrc", "-t", "0.25", "-id3v2_version", "0", "-write_id3v1", "0", "-f", "mp3", path)
	tags, err := rewriteAudioTags(t.Context(), path, map[string]string{"title": "Test"})
	if err != nil || tags.Title != "Test" || tags.Format != "mp3" {
		t.Fatalf("untagged input: %+v %v", tags, err)
	}
}

func TestEditValidationAndIsolation(t *testing.T) {
	for _, s := range []string{"", "-\n-\n-", "a\nb\nc\nd", "bad\x00tag", strings.Repeat("ж", 201)} {
		if len(parseTagChanges(s)) != 0 {
			t.Errorf("accepted %q", s)
		}
	}
	if c := parseTagChanges("-\r\nИмя\nАльбом"); len(c) != 2 || c["artist"] != "Имя" || c["album"] != "Альбом" {
		t.Fatalf("skip field: %v", c)
	}
	h := newBatchHarness(t)
	a := h.app
	m := batchMessage("")
	m.Audio = &tg.Audio{FileID: "my-audio", Title: "Original"}
	cmd := editCommand("/edit", m)
	cmd.Chat.Type = "group"
	a.handleMessage(cmd)
	if _, ok := a.tagPrompts.get(10); ok {
		t.Fatal("editor started outside private chat")
	}
	a.handleMessage(editCommand("/edit", m))
	prompt, ok := a.tagPrompts.get(10)
	if !ok || prompt.source.id != "my-audio" {
		t.Fatal("missing tag prompt")
	}
	reply := batchMessage("Renamed")
	reply.ReplyToMessage = &tg.Message{From: &a.bot.Self, MessageID: prompt.messageID, Chat: reply.Chat}
	reply.From.ID = 11
	if a.continueTagEdit(reply, "en") {
		t.Fatal("another user consumed a prompt")
	}
	reply.From.ID = 10
	reply.Chat.ID = 11
	if a.continueTagEdit(reply, "en") {
		t.Fatal("wrong chat consumed a prompt")
	}
	reply.Chat.ID = 10
	reply.ReplyToMessage.MessageID++
	if a.continueTagEdit(reply, "en") {
		t.Fatal("unrelated reply was intercepted")
	}
	reply.ReplyToMessage.MessageID--
	prompt.expires = time.Time{}
	a.tagPrompts.set(10, prompt)
	if !a.continueTagEdit(reply, "en") || h.count("getFile", h.snapshot()) != 0 {
		t.Fatal("expired edit was not rejected")
	}
	if _, ok := a.tagPrompts.get(10); ok {
		t.Fatal("expired prompt still in use")
	}
}

func TestEditRefusesOversizeAndDiskFull(t *testing.T) {
	a := newBatchHarness(t).app
	changes := map[string]string{"title": "New"}
	for _, tc := range []struct {
		size int64
		want error
	}{{a.fileLimit() + 1, errTelegramFileTooLarge}, {100, errDiskFull}} {
		a.disk = newDiskBudget(func() (int64, error) { return 1, nil }, 1024)
		if err := a.sendEditedTrack(t.Context(), 10, editSource{id: "track", size: tc.size}, changes); !errors.Is(err, tc.want) {
			t.Fatalf("size=%d got %v", tc.size, err)
		}
		if active, queued, _ := a.downloads.Snapshot(); active+queued != 0 {
			t.Fatal("leaked download slot")
		}
		if files, err := os.ReadDir(a.downloader.downloadDir); err != nil || len(files) != 0 {
			t.Fatalf("left temporary files: %v %v", files, err)
		}
	}
}

func TestEditAcceptsForwardOnlyAfterRequest(t *testing.T) {
	a := newBatchHarness(t).app
	m := batchMessage("")
	m.Audio = &tg.Audio{FileID: "forwarded", Title: "Original"}
	if a.continueTagEdit(m, "en") {
		t.Fatal("ordinary audio bypassed search")
	}
	a.handleMessage(editCommand("/edit", nil))
	if !a.continueTagEdit(m, "en") {
		t.Fatal("forwarded file without a reply was lost")
	}
	if a.continueTagEdit(m, "en") {
		t.Fatal("intercepted a second unrelated track")
	}
	p, ok := a.tagPrompts.get(10)
	if !ok || p.source.id != "forwarded" {
		t.Fatalf("missing tags prompt: %+v", p)
	}
}

func TestEditPreservesMP3Cover(t *testing.T) {
	if exec.Command("python3", "-I", "-c", "import mutagen").Run() != nil {
		t.Skip("requires Python mutagen")
	}
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip("requires " + bin)
		}
	}
	path := filepath.Join(t.TempDir(), "song.mp3")
	tagTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anullsrc=d=0.25", "-f", "lavfi", "-i", "color=c=red:s=64x64:d=0.04", "-map", "0:a", "-map", "1:v", "-c:v", "mjpeg", "-threads:v", "1", "-disposition:v", "attached_pic", "-metadata", "title=Original", path)
	image := func() []byte {
		return tagTool(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:v", "-c", "copy", "-f", "image2pipe", "-")
	}
	cover := image()
	tags, err := rewriteAudioTags(t.Context(), path, parseTagChanges("-\nSinger"))
	if err != nil || tags.Title != "Original" || tags.Artist != "Singer" || len(cover) == 0 || !bytes.Equal(cover, image()) {
		t.Fatalf("cover or tags changed: %+v %v", tags, err)
	}
}
