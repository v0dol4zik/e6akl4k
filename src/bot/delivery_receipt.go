package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// Only the ordered delivery consumer changes a receipt. A position is a slot
// in the original selection, not a file ID: repeated tracks remain independent.
type deliveryReceipt struct {
	Pending         pendingURL
	Format, Quality string
	Confirmed       map[int]bool
	mu              sync.Mutex // serialize confirmation through commit or receipt-only fallback
	store           *store
	id              int
	failed          bool
	cancelled       bool
	noticeDelivered bool // dispatch goroutine only; never serialized as media
}

type receiptKey struct{}

// Wait for an in-flight cancellation before deciding the shutdown outcome.
func (r *deliveryReceipt) wasCancelled() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancelled
}

func (r *deliveryReceipt) cancel() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancelled {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := r.store.finishUpdate(ctx, r.id, true); err != nil {
		return err
	}
	r.cancelled = true
	return nil
}

func receiptFrom(ctx context.Context) *deliveryReceipt {
	r, _ := ctx.Value(receiptKey{}).(*deliveryReceipt)
	return r
}

func (r *deliveryReceipt) complete() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.Confirmed) == 0 {
		return false
	}
	count := selectedTrackCount(r.Pending)
	if count < 1 || len(r.Confirmed) < count {
		return false
	}
	start := max(1, r.Pending.RangeStart)
	for i := range count {
		if !r.Confirmed[start+i] {
			return false
		}
	}
	return true
}

func (r *deliveryReceipt) sent(pos int) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Confirmed[pos]
}

// Persist independently of the cancelled request. An in-flight API call with
// no positive response remains ambiguous and must not be recorded as delivered.
func (r *deliveryReceipt) save() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.saveLocked()
}

func (r *deliveryReceipt) saveLocked() error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	return r.write(ctx, r.store.db)
}

func (r *deliveryReceipt) write(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO delivery_receipts(update_id,receipt)
 SELECT update_id,? FROM telegram_updates WHERE update_id=? AND status='pending'
 ON CONFLICT(update_id) DO UPDATE SET receipt=excluded.receipt`, data, r.id)
	return err
}

// Recovery keeps the SDK's original decoded positions. Metrics additionally
// require positive evidence of the media, not just a nil SDK error.
type confirmedPosition struct {
	position int
	measured bool
}

func (a *app) confirmPositions(r *deliveryReceipt, positions []confirmedPosition, cached bool) {
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
	}
	count := 0
	changed := false
	for _, p := range positions {
		if r != nil {
			if r.Confirmed[p.position] {
				continue
			}
			r.Confirmed[p.position] = true
			changed = true
		}
		if p.measured {
			count++
		}
	}
	if changed || count > 0 {
		a.store.recordTracks(r, count, cached)
	}
}

func confirmedAudio(m tg.Message) bool {
	return m.MessageID > 0 && m.Audio != nil && m.Audio.FileID != ""
}

func confirmedDocument(m tg.Message) bool {
	return m.MessageID > 0 && m.Document != nil && m.Document.FileID != ""
}

func (a *app) confirmMedia(r *deliveryReceipt, measured, cached bool, position int) {
	a.confirmPositions(r, []confirmedPosition{{position, measured}}, cached)
}

// The dispatcher serializes normal updates by owner. Priority cancellations
// and inline keystrokes bypass this registry; they never replace the owner.
func (a *app) receiptFor(userID int64) *deliveryReceipt {
	v, _ := a.receipts.Load(userID)
	r, _ := v.(*deliveryReceipt)
	return r
}

func (a *app) resumeDelivery(u tg.Update, r *deliveryReceipt) (bool, error) {
	var data []byte
	err := a.store.db.QueryRowContext(a.ctx, `SELECT receipt FROM delivery_receipts WHERE update_id=?`, u.UpdateID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if err = json.Unmarshal(data, r); err != nil {
		return true, err
	}
	p := r.Pending
	if p.UserID != updateOwnerKey(u) || r.Confirmed == nil {
		return true, errors.New("invalid delivery receipt")
	}
	if r.complete() {
		return true, nil
	}
	if !validDownloadOption(r.Format, r.Quality) {
		return true, errors.New("invalid delivery option")
	}
	p.ExpiresAt = time.Time{}
	key, err := a.storeURL(p)
	if err != nil {
		return true, err
	}
	a.startDownloadWithReceipt(p.UserID, p.ChatID, key, r.Format, r.Quality, a.langOrDefault(p.UserID), nil, r)
	return true, nil
}

// Position fallback for extractors that return a range without explicit indices.
func setDeliveryPositions(results []downloadResult, start int) {
	for i := range results {
		if results[i].Position == 0 {
			results[i].Position = start + i
		}
	}
}
