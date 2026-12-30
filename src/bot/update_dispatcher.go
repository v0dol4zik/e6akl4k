package main

import (
	"context"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// updateDispatcher preserves Telegram update order for a user while allowing
// unrelated users to be handled concurrently.
type updateDispatcher struct {
	mu          sync.Mutex
	changed     *sync.Cond
	capacity    int
	closed      bool
	queued      int
	active      int
	pending     map[int64][]dispatchJob
	ready       []int64
	busy        map[int64]int
	downloading func(int64) bool
}

type dispatchJob struct {
	update   tgbotapi.Update
	received time.Time
	readOnly bool // reserved for a private menu beside an active download
}

func newUpdateDispatcher(capacity int) *updateDispatcher {
	if capacity < 1 {
		capacity = 1
	}
	d := &updateDispatcher{
		capacity: capacity,
		pending:  make(map[int64][]dispatchJob),
		busy:     make(map[int64]int),
	}
	d.changed = sync.NewCond(&d.mu)
	return d
}

func (d *updateDispatcher) submit(ctx context.Context, job dispatchJob) bool {
	key := updateOwnerKey(job.update)
	d.mu.Lock()
	defer d.mu.Unlock()
	stopWakeup := context.AfterFunc(ctx, func() {
		d.mu.Lock()
		d.changed.Broadcast()
		d.mu.Unlock()
	})
	defer stopWakeup()
	for !d.closed && d.queued >= d.capacity && ctx.Err() == nil {
		d.changed.Wait()
	}
	if d.closed || ctx.Err() != nil {
		return false
	}
	wasEmpty := len(d.pending[key]) == 0
	d.pending[key] = append(d.pending[key], job)
	d.queued++
	if wasEmpty {
		d.schedule(key)
	}
	return true
}

// schedule considers only the head of the owner's FIFO. One informational
// command may share a worker pool with a long-running download. The next
// mutating update must wait for BOTH handlers, regardless of completion order.
func (d *updateDispatcher) schedule(key int64) {
	jobs := d.pending[key]
	if len(jobs) == 0 || jobs[0].readOnly {
		return
	} // already scheduled beside a download
	if d.busy[key] > 0 {
		if d.busy[key] != 1 || !privateMenu(jobs[0].update) || d.downloading == nil || !d.downloading(key) {
			return
		}
		jobs[0].readOnly = true
	}
	d.ready = append(d.ready, key)
	d.changed.Signal()
}

func privateMenu(u tgbotapi.Update) bool {
	m := u.Message
	return m != nil && m.From != nil && inOwnPrivateChat(m, m.From.ID) &&
		(m.Text == "/help" || m.Text == "/settings") && m.IsCommand() && m.Entities[0].Length == len(m.Text)
}

func (d *updateDispatcher) take() (int64, dispatchJob, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for len(d.ready) == 0 {
		if d.closed && d.active == 0 {
			return 0, dispatchJob{}, false
		}
		d.changed.Wait()
	}
	key := d.ready[0]
	d.ready = d.ready[1:]
	queue := d.pending[key]
	job := queue[0]
	if len(queue) == 1 {
		delete(d.pending, key)
	} else {
		d.pending[key] = queue[1:]
	}
	d.queued--
	d.active++
	d.busy[key]++
	d.changed.Broadcast()
	return key, job, true
}

func (d *updateDispatcher) done(key int64) {
	d.mu.Lock()
	d.busy[key]--
	if d.busy[key] == 0 {
		delete(d.busy, key)
	}
	d.schedule(key)
	if d.active > 0 {
		d.active--
	}
	d.changed.Broadcast()
	d.mu.Unlock()
}

func (d *updateDispatcher) close() {
	d.mu.Lock()
	d.closed = true
	d.changed.Broadcast()
	d.mu.Unlock()
}

func priorityUpdate(update tgbotapi.Update) bool {
	return update.CallbackQuery != nil && (strings.HasPrefix(update.CallbackQuery.Data, "cancel_download:") || strings.HasPrefix(update.CallbackQuery.Data, "inline_cancel:"))
}

func updateOwnerKey(update tgbotapi.Update) int64 {
	if update.InlineQuery != nil {
		// Inline queries arrive on every keystroke and must not wait for one another or for the
		// user's download: a newer query cancels the older one through inlineService.beginQuery.
		return -int64(update.UpdateID) - 1
	}
	switch {
	case update.Message != nil && update.Message.From != nil:
		return update.Message.From.ID
	case update.CallbackQuery != nil && update.CallbackQuery.From != nil:
		return update.CallbackQuery.From.ID
	case update.ChosenInlineResult != nil && update.ChosenInlineResult.From != nil:
		return update.ChosenInlineResult.From.ID
	default:
		// Unknown updates must not block one another.
		return -int64(update.UpdateID) - 1
	}
}
