package main

import (
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUnreadableUpdateRecovery(t *testing.T) {
	a, s := newMetricsTestApp(t)
	ctx := t.Context()
	h := observabilityHandler(a)
	check := func(path string, code int, marker string) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != code || !strings.Contains(w.Body.String(), marker) || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	_, err := s.db.Exec(`INSERT INTO telegram_updates(update_id,payload,created_at,updated_at) VALUES
 (1,'{private',1,1),(2,'{"update_id":"invalid"}',1,1),(3,'{"update_id":4}',1,1),
 (4,'{"update_id":4}',1,1),(5,'{"update_id":"bad","callback_query":{"data":"inline_cancel:key"}}',1,1),
 (6,'{"update_id":6,"callback_query":{"data":"cancel_download:key"}}',1,1);
 INSERT INTO delivery_receipts VALUES(1,x'01')`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.restorePersistedUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{4, 6} {
		u, ok, err := s.takePersistedUpdate(ctx, id == 6)
		if err != nil || !ok || u.UpdateID != id {
			t.Fatal(u, ok, err)
		}
		if err = s.finishUpdate(ctx, id, true); err != nil {
			t.Fatal(err)
		}
	}
	check("/healthz", 503, `"quarantined_updates":4`)
	check("/readyz", 200, `"update_queue":"quarantined"`)
	check("/metrics", 200, "musicbot_updates_quarantined 4\n")
	if err = s.restorePersistedUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.discardPendingUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	checkMigrationValue(t, s.db, `SELECT COUNT(*) FROM telegram_updates WHERE status='quarantined' AND length(payload)>0`, 4)
	checkMigrationValue(t, s.db, `SELECT count(*) FROM delivery_receipts WHERE update_id=1`, 1)
	if added, err := s.persistUpdate(ctx, tg.Update{UpdateID: 1}); err != nil || added {
		t.Fatal(added, err)
	}
	// The operator repairs a single row. The others remain untouched.
	_, err = s.db.Exec(`UPDATE telegram_updates SET status='pending',payload='{"update_id":2}' WHERE update_id=2 AND status='quarantined'`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.restorePersistedUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	u, ok, err := s.takePersistedUpdate(ctx, false)
	if err != nil || !ok || u.UpdateID != 2 {
		t.Fatal(u, ok, err)
	}
	check("/healthz", 503, `"quarantined_updates":3`)
}
func TestQueueFailureDoesNotQuarantineOrMaskOtherLane(t *testing.T) {
	a, s := newMetricsTestApp(t)
	ctx := t.Context()
	if _, err := s.persistUpdate(ctx, tg.Update{UpdateID: 7}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER blocked BEFORE UPDATE OF dispatched ON telegram_updates BEGIN SELECT RAISE(ABORT,'busy');END`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.takePersistedUpdate(ctx, false); err == nil {
		t.Fatal("expected dispatch failure")
	}
	if _, _, err := s.takePersistedUpdate(ctx, true); err != nil {
		t.Fatal(err)
	}
	if status, ok := a.checkHealth(ctx, true); ok || status.UpdateQueue != "error" || status.QuarantinedUpdates != 0 {
		t.Fatal(status)
	}
	if _, err := s.db.Exec(`DROP TRIGGER blocked`); err != nil {
		t.Fatal(err)
	}
	if u, ok, err := s.takePersistedUpdate(ctx, false); !ok || u.UpdateID != 7 || err != nil {
		t.Fatal(u, ok, err)
	}
	if status, ok := a.health(ctx); !ok || status.UpdateQueue != "ok" {
		t.Fatal(status)
	}
}
