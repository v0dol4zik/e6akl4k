package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"modernc.org/sqlite"
)

func checkUpdateRow(t *testing.T, s *store, id int, status string, payload []byte) {
	t.Helper()
	var got string
	var data []byte
	if err := s.db.QueryRow(`SELECT status,payload FROM telegram_updates WHERE update_id=? AND typeof(payload)='blob'`, id).Scan(&got, &data); err != nil {
		t.Fatal(err)
	}
	if got != status || !bytes.Equal(data, payload) {
		t.Fatalf("update %d: %s (%d bytes), want %s (%d bytes)", id, got, len(data), status, len(payload))
	}
}

func TestCompletedUpdateRetention(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(filepath.Join(t.TempDir(), "updates.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u := tg.Update{UpdateID: 17, Message: &tg.Message{Text: "synthetic message"}}
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.persistUpdate(ctx, u); err != nil || !ok {
		t.Fatal(ok, err)
	}
	checkUpdateRow(t, s, 17, "pending", raw)
	if err = s.finishUpdate(ctx, 17, false); err != nil {
		t.Fatal(err)
	}
	checkUpdateRow(t, s, 17, "pending", raw)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if ok, err := s.persistUpdate(ctx, u); err != nil || ok {
				t.Errorf("duplicate inserted=%v err=%v", ok, err)
			}
		})
	}
	err = s.finishUpdate(ctx, 17, true)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	checkUpdateRow(t, s, 17, "done", nil)
	if ok, err := s.persistUpdate(ctx, u); err != nil || ok {
		t.Fatal(ok, err)
	}
	if _, err = s.db.Exec(`UPDATE telegram_updates SET updated_at=unixepoch()-8*86400`); err != nil {
		t.Fatal(err)
	}
	for _, success := range []bool{true, false} {
		if err = s.finishUpdate(ctx, 17, success); err != nil {
			t.Fatal(err)
		}
	}
	checkUpdateRow(t, s, 17, "done", nil)
	if err = s.cleanup(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	checkMigrationValue(t, s.db, `SELECT count(*) FROM telegram_updates`, 0)
}

func TestUpdateRetentionRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	migrationFixture(t, path, legacyPartialSchema+`INSERT INTO telegram_updates VALUES(18,x'7b7d','done',0,1,2);`)
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.restorePersistedUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	checkUpdateRow(t, s, 18, "done", nil)
	checkMigrationValue(t, s.db, `SELECT updated_at FROM telegram_updates WHERE update_id=18`, 2)
	checkUpdateRow(t, s, 17, "pending", []byte("{}"))
	if _, err = s.db.Exec(`CREATE TRIGGER no_rewrite BEFORE UPDATE OF payload ON telegram_updates BEGIN SELECT RAISE(ABORT,'rewritten'); END`); err != nil {
		t.Fatal(err)
	}
	if err = s.restorePersistedUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.pendingUpdates(ctx); err != nil || len(pending) != 1 {
		t.Fatal(len(pending), err)
	}
}

func TestUpdateRetentionFailedAck(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	u := tg.Update{UpdateID: 12, Message: batchMessage("https://youtu.be/abcdef12345")}
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.persistUpdate(ctx, u); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.takePersistedUpdate(ctx, false); err != nil || !ok {
		t.Fatal(ok, err)
	}
	r := &deliveryReceipt{id: 12, store: s, Pending: pendingURL{UserID: 10}, Confirmed: map[int]bool{1: true}}
	if err = r.save(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`CREATE TRIGGER fail_ack AFTER DELETE ON delivery_receipts BEGIN SELECT RAISE(ABORT,'ack failed'); END`); err != nil {
		t.Fatal(err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	var poll updatePollStatus
	poll.finish(stopped, s, 12, true)
	if poll.finishing.Load() != 1 {
		t.Fatal("ack failure not tracked")
	}
	checkUpdateRow(t, s, 12, "pending", raw)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.restorePersistedUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	checkUpdateRow(t, s, 12, "pending", raw)
	checkMigrationValue(t, s.db, `SELECT count(*) FROM delivery_receipts WHERE update_id=12`, 1)
	next, ok, err := s.takePersistedUpdate(ctx, false)
	if err != nil || !ok || next.UpdateID != 12 {
		t.Fatal(ok, err)
	}
	a := &app{ctx: ctx, store: s}
	if !a.handleUpdate(next) {
		t.Fatal("confirmed delivery did not resume")
	}
	if _, err = s.db.Exec(`DROP TRIGGER fail_ack`); err != nil {
		t.Fatal(err)
	}
	if err = s.finishUpdate(ctx, 12, true); err != nil {
		t.Fatal(err)
	}
	checkUpdateRow(t, s, 12, "done", nil)
	checkMigrationValue(t, s.db, `SELECT count(*) FROM delivery_receipts`, 0)
}

func TestUpdateRetentionBatches(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "updates.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	// Abort partway through the second batch: only the first should commit.
	_, err = s.db.Exec(`WITH RECURSIVE ids(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM ids WHERE i<10000)
 INSERT INTO telegram_updates(update_id,payload,status,created_at,updated_at)
 SELECT i,CAST(printf('{"update_id":%d,"message":{"text":"%01024d"}}',i,i) AS BLOB),'done',1,2 FROM ids;
 CREATE TRIGGER fail_batch BEFORE UPDATE OF payload ON telegram_updates WHEN NEW.update_id=750
 BEGIN SELECT RAISE(ABORT,'batch failed'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.restorePersistedUpdates(ctx); err == nil {
		t.Fatal("ignored cleanup failure")
	}
	checkMigrationValue(t, s.db, `SELECT count(*) FROM telegram_updates WHERE payload=x''`, 500)
	if _, err = s.db.Exec(`DROP TRIGGER fail_batch`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err = s.restorePersistedUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("cleared 9500 remaining payloads in %s", time.Since(start))
	checkMigrationValue(t, s.db, `SELECT count(*) FROM telegram_updates WHERE status='done' AND payload=x'' AND updated_at=2`, 10000)
	start = time.Now()
	if err = s.restorePersistedUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("already cleared startup in %s", time.Since(start))
}

func TestFinishUpdateNoWrite(t *testing.T) {
	ctx := t.Context()
	s, err := openStore(filepath.Join(t.TempDir(), "updates.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	var poll updatePollStatus
	poll.finish(stopped, s, 1, true)
	if poll.finishing.Load() != 1 {
		t.Fatal("missing update acknowledged")
	}
	if _, err = s.db.Exec(`INSERT INTO telegram_updates(update_id,payload,status,created_at,updated_at) VALUES
 (2,x'7b7d','pending',1,1),(3,x'7b7d','unknown',1,1);
 INSERT INTO delivery_receipts VALUES(2,x'7b7d');
 CREATE TRIGGER ignore_ack BEFORE UPDATE ON telegram_updates BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{2, 3} {
		if err = s.finishUpdate(ctx, id, true); err == nil {
			t.Fatalf("acknowledged unchanged update %d", id)
		}
	}
	checkUpdateRow(t, s, 2, "pending", []byte("{}"))
	if err = s.discardPendingUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	checkMigrationValue(t, s.db, `SELECT count(*) FROM delivery_receipts`, 0)
	if err = s.finishUpdate(ctx, 2, false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("after discard: %v", err)
	}
	checkUpdateRow(t, s, 3, "unknown", []byte("{}"))
}

func TestUpdateRetentionBoundaries(t *testing.T) {
	for _, n := range []int{0, 2, 499, 500, 501, 1000} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			s, err := openStore(filepath.Join(t.TempDir(), "updates.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if n > 0 {
				_, err = s.db.Exec(`WITH RECURSIVE ids(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM ids WHERE i<?)
 INSERT INTO telegram_updates(update_id,payload,status,priority,dispatched,created_at,updated_at)
 SELECT CASE i WHEN 1 THEN -9223372036854775808 WHEN ? THEN 9223372036854775807 ELSE 10*i END,
 x'7b7d','done',1,1,1,2 FROM ids`, n, n)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = s.db.Exec(`INSERT INTO telegram_updates(update_id,payload,status,created_at,updated_at) VALUES
 (21,x'7b207d','pending',3,4),(22,x'','done',5,6);
 INSERT INTO delivery_receipts VALUES (21,x'01'),(22,x'02');
 CREATE TRIGGER guard_cleanup BEFORE UPDATE ON telegram_updates
 WHEN OLD.status!='done' OR length(OLD.payload)=0 OR NEW.update_id!=OLD.update_id
 OR NEW.status!=OLD.status OR NEW.priority!=OLD.priority OR NEW.dispatched!=OLD.dispatched
 OR NEW.created_at!=OLD.created_at OR NEW.updated_at!=OLD.updated_at
 BEGIN SELECT RAISE(ABORT,'unexpected rewrite'); END`); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err = s.clearCompletedPayloads(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			checkMigrationValue(t, s.db, `SELECT count(*) FROM telegram_updates WHERE status='done' AND payload=x'' AND updated_at=2`, n)
			if n > 0 {
				checkUpdateRow(t, s, 21, "pending", []byte("{ }"))
				checkMigrationValue(t, s.db, `SELECT count(*) FROM delivery_receipts`, 2)
			}
		})
	}
}

func TestUpdateRetentionCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := openStore(filepath.Join(t.TempDir(), "updates.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.db.Exec(`WITH RECURSIVE ids(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM ids WHERE i<1500)
 INSERT INTO telegram_updates(update_id,payload,status,created_at,updated_at)
 SELECT i,x'7b7d','done',1,2 FROM ids;
 INSERT INTO telegram_updates(update_id,payload,created_at,updated_at) VALUES(0,x'7b207d',1,2);
 INSERT INTO delivery_receipts VALUES(0,x'01')`); err != nil {
		t.Fatal(err)
	}
	// The store uses a single connection. Cancel inside the second UPDATE,
	// without depending on wall time or the speed of the SQLite interrupt.
	hook := func(fn sqlite.PreUpdateHookFn) {
		t.Helper()
		conn, err := s.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err = conn.Raw(func(c any) error { c.(sqlite.HookRegisterer).RegisterPreUpdateHook(fn); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	hook(func(d sqlite.SQLitePreUpdateData) {
		if d.OldRowID == 750 {
			cancel()
		}
	})
	err = s.restorePersistedUpdates(ctx)
	hook(nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("restore: %v", err)
	}
	checkMigrationValue(t, s.db, `SELECT count(*) FROM telegram_updates WHERE update_id BETWEEN 1 AND 500 AND payload=x''`, 500)
	checkMigrationValue(t, s.db, `SELECT count(*) IN (0,500) FROM telegram_updates WHERE update_id BETWEEN 501 AND 1000 AND payload=x''`, 1)
	checkMigrationValue(t, s.db, `SELECT count(*) FROM telegram_updates WHERE update_id>1000 AND payload=x'7b7d'`, 500)
	if err = s.restorePersistedUpdates(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkMigrationValue(t, s.db, `SELECT count(*) FROM telegram_updates WHERE payload=x''`, 1500)
	checkUpdateRow(t, s, 0, "pending", []byte("{ }"))
	checkMigrationValue(t, s.db, `SELECT hex(receipt) FROM delivery_receipts WHERE update_id=0`, "01")
}
