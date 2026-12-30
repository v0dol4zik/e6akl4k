package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"musicbot/src/internal/extractors"
	"musicbot/src/internal/locale"
	"musicbot/src/internal/queue"
	"musicbot/src/internal/telegram"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type editSource struct {
	id, name, title, artist string
	size                    int64
}

// A prompt belongs to one user and one specific private-chat reply. No
// uploaded audio is kept between steps, and unrelated text remains a search.
type tagPrompt struct {
	chatID    int64
	messageID int
	expires   time.Time
	source    editSource
}

func tagSource(m *tg.Message) editSource {
	if m == nil {
		return editSource{}
	}
	if f := m.Audio; f != nil {
		return editSource{id: f.FileID, name: f.FileName, title: f.Title, artist: f.Performer, size: int64(f.FileSize)}
	}
	if f := m.Document; f != nil {
		switch strings.ToLower(filepath.Ext(f.FileName)) {
		case ".mp3", ".m4a", ".flac", ".ogg", ".opus":
			return editSource{id: f.FileID, name: f.FileName, size: int64(f.FileSize)}
		}
	}
	return editSource{}
}

func (a *app) askForTags(m *tg.Message, lang string, source editSource) {
	text := locale.Text("edit_source", lang)
	if source.id != "" {
		label := firstNonEmpty(source.title, source.name, locale.Text("command_edit", lang))
		if source.artist != "" {
			label = source.artist + " — " + label
		}
		text = locale.Text("edit_fields", lang, "track", shortenRunes(label, 200))
	}
	prompt := tg.NewMessage(m.Chat.ID, text)
	prompt.ReplyMarkup = tg.ForceReply{ForceReply: true}
	sent, err := telegram.SendContext(a.ctx, a.bot, prompt)
	if err != nil || sent.MessageID <= 0 {
		return
	}
	a.mu.Lock()
	a.tagPrompts.set(m.From.ID, tagPrompt{chatID: m.Chat.ID, messageID: sent.MessageID, expires: time.Now().Add(15 * time.Minute), source: source})
	a.mu.Unlock()
}

func (a *app) startTagEdit(m *tg.Message, lang string) {
	if !a.allowUserRequest(m.Chat.ID, m.From.ID, lang) {
		return
	}
	a.mu.Lock()
	a.tagPrompts.delete(m.From.ID)
	a.mu.Unlock()
	source := tagSource(m.ReplyToMessage)
	args := strings.TrimSpace(m.CommandArguments())
	if source.id == "" || args == "" {
		a.askForTags(m, lang, source)
		return
	}
	a.editTrack(m, source, args, lang)
}

func (a *app) continueTagEdit(m *tg.Message, lang string) bool {
	reply := m.ReplyToMessage
	if reply == nil && m.Audio == nil && m.Document == nil {
		return false
	}
	a.mu.Lock()
	p, ok := a.tagPrompts.get(m.From.ID)
	if !ok || p.chatID != m.Chat.ID {
		a.mu.Unlock()
		return false
	}
	// Telegram forwards may arrive without reply_to_message. Only take the
	// next supported file while the user is explicitly choosing a source.
	explicit := reply != nil && reply.From != nil && reply.From.ID == a.bot.Self.ID && reply.MessageID == p.messageID
	forwarded := reply == nil && p.source.id == "" && tagSource(m).id != ""
	expired := time.Now().After(p.expires)
	if explicit || forwarded || expired {
		a.tagPrompts.delete(m.From.ID)
	}
	a.mu.Unlock()
	if !explicit && (!forwarded || expired) {
		return false
	}
	if expired {
		a.sendText(m.Chat.ID, locale.Text("edit_expired", lang), "", nil)
		return true
	}
	if !a.allowUserRequest(m.Chat.ID, m.From.ID, lang) {
		return true
	}
	if p.source.id == "" {
		a.askForTags(m, lang, tagSource(m))
	} else {
		a.editTrack(m, p.source, m.Text, lang)
	}
	return true
}

func parseTagChanges(text string) map[string]string {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n")), "\n")
	keys := []string{"title", "artist", "album"}
	if len(lines) > len(keys) {
		return nil
	}
	changes := make(map[string]string)
	for i, line := range lines {
		v := strings.TrimSpace(line)
		if v == "" || v == "-" {
			continue
		}
		if utf8.RuneCountInString(v) > maxTitleLength || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return nil
		}
		changes[keys[i]] = v
	}
	return changes
}

func (a *app) editTrack(m *tg.Message, source editSource, text, lang string) {
	changes := parseTagChanges(text)
	if len(changes) == 0 {
		a.sendText(m.Chat.ID, locale.Text("edit_invalid", lang), "", nil)
		a.askForTags(m, lang, source)
		return
	}
	if !a.beginUserDownload(m.From.ID) {
		a.sendText(m.Chat.ID, locale.Text("user_download_active", lang), "", nil)
		return
	}
	defer a.finishUserDownload(m.From.ID)
	ctx, cancel := context.WithTimeout(a.ctx, 3*time.Minute)
	defer cancel()
	status := a.sendText(m.Chat.ID, locale.Text("edit_working", lang), "", nil)
	err := a.sendEditedTrack(ctx, m.Chat.ID, source, changes)
	if err == nil {
		a.deleteStatusMessage(status)
		return
	}
	key := "edit_failed"
	switch {
	case errors.Is(err, queue.ErrFull):
		key = "queue_full"
	case errors.Is(err, errDiskFull) || diskSpaceError(err):
		key = "disk_busy"
	case errors.Is(err, errTelegramFileTooLarge):
		key = "edit_large"
	}
	a.replaceStatusText(m.Chat.ID, status, locale.Text(key, lang))
}

// Changes apply only to a private Telegram copy. Never put this personalized
// file in the source cache or mutate a file shared by download recipients.
func (a *app) sendEditedTrack(ctx context.Context, chatID int64, source editSource, changes map[string]string) error {
	limit := a.fileLimit()
	if a.cfg.TelegramAPIURL == "" {
		limit = min(limit, 20<<20)
	}
	if source.size > limit {
		return errTelegramFileTooLarge
	}
	if source.size > 0 {
		limit = source.size
	}
	_, release, err := a.downloads.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	dir, err := os.MkdirTemp(a.downloader.downloadDir, "edit-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	work, finish, err := monitorDiskWrite(withDiskBudget(ctx, a.disk), dir, 2*limit+(1<<20))
	if err != nil {
		return err
	}
	defer finish()
	path := filepath.Join(dir, "track")
	if err := a.downloadTelegramFile(work, source.id, path, limit); err != nil {
		return firstError(context.Cause(work), err)
	}
	tags, err := rewriteAudioTags(work, path, changes)
	if err != nil {
		return err
	}
	if err := checkpointDiskWrite(work); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() > a.fileLimit() {
		return errTelegramFileTooLarge
	}
	// Only hand off after admission: a slow Telegram connection must not
	// create an unbounded queue of edited files. Keep the disk lease and
	// per-user guard through the upload. Gate releases are idempotent.
	_, finishUpload, err := a.editUploads.AcquireContinuation(work, nil)
	if err != nil {
		return firstError(context.Cause(work), err)
	}
	defer finishUpload()
	release()
	title := firstNonEmpty(tags.Title, source.title, strings.TrimSuffix(source.name, filepath.Ext(source.name)), "Track")
	artist := firstNonEmpty(tags.Artist, source.artist)
	name := downloadFileName(downloadResult{FilePath: "track." + tags.Format, Title: title, Artist: artist})
	progress := newUploadBatchProgress(work, nil, info.Size())
	defer progress.cancel()
	file := progressFile{path: path, name: name, progress: progress}
	var request tg.Chattable = tg.NewDocument(chatID, file)
	if telegramAudioFormat(tags.Format) {
		audio := tg.NewAudio(chatID, file)
		audio.Title, audio.Performer = title, artist
		request = audio
	}
	_, err = telegram.SendContext(work, a.bot, request)
	return err
}

type editedTags struct{ Format, Title, Artist string }

func rewriteAudioTags(ctx context.Context, path string, changes map[string]string) (editedTags, error) {
	var tags editedTags
	data, err := json.Marshal(changes)
	if err != nil {
		return tags, err
	}
	cmd := mediaCommand(ctx, "python3", "-I", "-c", extractors.EditTags, path)
	cmd.Stdin = bytes.NewReader(data)
	out, stderr := &limitedBuffer{limit: 8192}, &limitedBuffer{limit: 4096}
	cmd.Stdout, cmd.Stderr = out, stderr
	err = runMediaCommand(ctx, cmd)
	if errors.Is(err, errGroupUnresolved) {
		return tags, err
	}
	if diskErr := diskCommandError(ctx, err, stderr.String()); diskErr != nil {
		return tags, diskErr
	}
	if err != nil {
		return tags, err
	}
	if err = json.Unmarshal(out.buf.Bytes(), &tags); err != nil {
		return tags, err
	}
	return tags, nil
}
