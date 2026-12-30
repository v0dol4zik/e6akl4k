package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/telegram"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type statusReporter struct {
	ctx       context.Context
	app       *app
	message   *tgbotapi.Message
	lang      string
	cancelKey string
	updates   chan string
	cancel    context.CancelFunc
	done      chan struct{}
	mu        sync.Mutex
	lastAt    time.Time
	lastPct   int
}

type statusReporterContextKey struct{}

func withStatusReporter(ctx context.Context, reporter *statusReporter) context.Context {
	if reporter == nil {
		return ctx
	}
	return context.WithValue(ctx, statusReporterContextKey{}, reporter)
}

func statusReporterFromContext(ctx context.Context) *statusReporter {
	reporter, _ := ctx.Value(statusReporterContextKey{}).(*statusReporter)
	return reporter
}

func newStatusReporter(ctx context.Context, application *app, message *tgbotapi.Message, lang, cancelKey string) *statusReporter {
	if application == nil || message == nil {
		return &statusReporter{ctx: ctx}
	}
	reporterCtx, cancel := context.WithCancel(ctx)
	reporter := &statusReporter{ctx: ctx, app: application, message: message, lang: lang, cancelKey: cancelKey, updates: make(chan string, 1), cancel: cancel, lastPct: -1}
	reporter.done = make(chan struct{})
	go reporter.loop(reporterCtx)
	return reporter
}

func (r *statusReporter) loop(ctx context.Context) {
	defer close(r.done)
	for {
		select {
		case text := <-r.updates:
			edit := tgbotapi.NewEditMessageTextAndMarkup(r.message.Chat.ID, r.message.MessageID, text, *downloadCancelKeyboard(r.cancelKey, r.lang))
			edit.ParseMode = "HTML"
			_, _ = telegram.SendContext(ctx, r.app.bot, edit)
		case <-ctx.Done():
			return
		}
	}
}

// The download owner stops progress before terminal feedback. If a transport
// ignores cancellation, don't race its outstanding edit on the same message.
func (r *statusReporter) close() *tgbotapi.Message {
	if r.cancel == nil {
		return r.message
	}
	r.cancel()
	select {
	case <-r.done:
		return r.message
	case <-time.After(cancelFeedbackTimeout):
		return nil
	}
}

func (r *statusReporter) stage(text string) {
	if r == nil || r.updates == nil {
		return
	}
	select {
	case r.updates <- text:
	default:
		select {
		case <-r.updates:
		default:
		}
		select {
		case r.updates <- text:
		default:
		}
	}
}

// Do not let a prefetched batch overwrite the previous archive's upload.
// Count distinct jobs, not playlist indices: completions can be out of order.
func (r *statusReporter) albumProgress(total int) func() {
	if r == nil || r.updates == nil {
		return nil
	}
	op := mediaOperationFromContext(r.ctx)
	if op == nil || op.tracks <= playlistZIPThreshold || op.tracks > playlistZIPBatchSize(op.format, op.quality) {
		return nil
	}
	var mu sync.Mutex
	var last time.Time
	completed := 0
	return func() {
		mu.Lock()
		defer mu.Unlock()
		completed++
		if completed == total || time.Since(last) < time.Second {
			return
		}
		last = time.Now()
		r.stage(locale.Text("zip_progress", r.lang, "done", strconv.Itoa(completed), "total", strconv.Itoa(total)))
	}
}

func (r *statusReporter) upload(done, total int64) {
	if r == nil || total <= 0 {
		return
	}
	if done > total {
		done = total
	}
	percent := int(done * 100 / total)
	now := time.Now()
	r.mu.Lock()
	if percent < 100 && percent-r.lastPct < 5 && now.Sub(r.lastAt) < 2*time.Second {
		r.mu.Unlock()
		return
	}
	r.lastPct, r.lastAt = percent, now
	r.mu.Unlock()
	if percent == 100 {
		// The whole file is sent, but Telegram answers only after it has stored it, which takes a
		// while for a large one.
		r.stage(locale.Text("upload_processing", r.lang, "total", humanSize(total, r.lang)))
		return
	}
	r.stage(locale.Text("upload_progress", r.lang, "percent", strconv.Itoa(percent), "done", humanSize(done, r.lang), "total", humanSize(total, r.lang)))
}

type uploadBatchProgress struct {
	mu       sync.Mutex
	reporter *statusReporter
	ctx      context.Context
	cancel   context.CancelFunc
	total    int64
	files    map[string]int64
}

func newUploadBatchProgress(ctx context.Context, reporter *statusReporter, total int64) *uploadBatchProgress {
	// Close readers left behind by Telegram's multipart writer even if the job continues.
	ctx, cancel := context.WithCancel(ctx)
	return &uploadBatchProgress{reporter: reporter, ctx: ctx, cancel: cancel, total: total, files: make(map[string]int64)}
}

func (p *uploadBatchProgress) update(path string, read int64) {
	if p == nil || p.reporter == nil {
		return
	}
	p.mu.Lock()
	if read > p.files[path] {
		p.files[path] = read
	}
	var done int64
	for _, size := range p.files {
		done += size
	}
	p.mu.Unlock()
	p.reporter.upload(done, p.total)
}

type progressFile struct {
	path     string
	name     string
	progress *uploadBatchProgress
}

func (file progressFile) NeedsUpload() bool { return true }
func (file progressFile) SendData() string  { panic("progressFile must be uploaded") }
func (file progressFile) UploadData() (string, io.Reader, error) {
	if file.progress != nil && file.progress.ctx.Err() != nil {
		return "", nil, file.progress.ctx.Err()
	}
	handle, err := os.Open(file.path)
	if err != nil {
		return "", nil, err
	}
	name := file.name
	if name == "" {
		name = filepath.Base(file.path)
	}
	reader := &progressReader{file: handle, path: file.path, progress: file.progress}
	if file.progress != nil {
		reader.stop = context.AfterFunc(file.progress.ctx, func() { _ = handle.Close() })
	}
	return name, reader, nil
}

func uploadFileForResult(result downloadResult, progress *uploadBatchProgress) progressFile {
	return progressFile{path: result.FilePath, name: downloadFileName(result), progress: progress}
}

type progressReader struct {
	file     *os.File
	path     string
	read     int64
	stop     func() bool
	progress *uploadBatchProgress
}

func (reader *progressReader) Read(buffer []byte) (int, error) {
	count, err := reader.file.Read(buffer)
	reader.read += int64(count)
	if reader.progress != nil {
		reader.progress.update(reader.path, reader.read)
	}
	return count, err
}

func (reader *progressReader) Close() error {
	if reader.stop != nil {
		reader.stop()
	}
	return reader.file.Close()
}
