package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"musicbot/src/internal/locale"
)

func TestDirectNoticeConsentRetries(t *testing.T) {
	for _, method := range []string{"sendMessage", "copyMessage"} {
		for _, scenario := range []string{"opt out", "deleted", "read error", "still subscribed"} {
			t.Run(method+"/"+scenario, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a, s, bot := newNoticeTestApp(t)
					msg := lastfmCommand(10, "/msg 11 hi")
					if method == "copyMessage" {
						msg = lastfmCommand(10, "/msg 11")
						msg.ReplyToMessage = &tg.Message{MessageID: 42}
					}
					start := time.Now()
					var attempts []time.Duration
					bot.onSend = func(id string, w http.ResponseWriter) bool {
						if id != "11" {
							return false
						}
						attempts = append(attempts, time.Since(start))
						if len(attempts) > 2 {
							return false
						}
						w.WriteHeader(http.StatusTooManyRequests)
						fmt.Fprintf(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":%d}}`, len(attempts)+1)
						return true
					}
					done := make(chan struct{})
					go func() { defer close(done); a.handleMessage(msg) }()
					time.Sleep(4 * time.Second)
					key := "notice_inactive_one"
					want := []time.Duration{0, 2 * time.Second}
					var err error
					switch scenario {
					case "opt out":
						err = s.setNotificationsOff(a.ctx, 11, true)
					case "deleted":
						_, err = s.db.Exec(`DELETE FROM users WHERE user_id=11`)
					case "read error":
						_, err = s.db.Exec(`UPDATE users SET notifications_off='invalid' WHERE user_id=11`)
						key = "notice_check_failed"
					case "still subscribed":
						key = "notice_sent_one"
						want = append(want, 5*time.Second)
					}
					if err != nil {
						t.Fatal(err)
					}
					<-done
					if !slices.Equal(attempts, want) {
						t.Errorf("attempts=%v want=%v", attempts, want)
					}
					calls := bot.snapshot()
					if len(calls) != len(attempts)+1 {
						t.Fatalf("calls=%+v", calls)
					}
					for _, c := range calls[:len(attempts)] {
						if c.method != method || c.chatID != "11" || !strings.Contains(c.markup, "ntf:11:off:n") || method == "copyMessage" && (c.fromChat != "10" || c.messageID != "42") {
							t.Fatalf("wrong delivery: %+v", c)
						}
					}
					if c := calls[len(attempts)]; c.chatID != "10" || c.text != locale.Text(key, "en", "id", "11") {
						t.Errorf("unexpected report: %+v", c)
					}
					checkDirectAudit(t, s, scenario == "still subscribed")
				})
			})
		}
	}
}

func checkDirectAudit(t *testing.T, s *store, delivered bool) {
	t.Helper()
	want := 0
	if delivered {
		want = 1
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM admin_audit WHERE action='msg'`).Scan(&n); err != nil || n != want {
		t.Errorf("recorded successes=%d want=%d: %v", n, want, err)
	}
}

func TestDirectNoticeUnavailableConsent(t *testing.T) {
	for _, mode := range []string{"missing", "invalid", "group"} {
		t.Run(mode, func(t *testing.T) {
			a, s, bot := newNoticeTestApp(t)
			a.setLang(10, "ru")
			query := `UPDATE users SET notifications_off='invalid-private' WHERE user_id=11`
			key := "notice_check_failed"
			msg := lastfmCommand(10, "/msg 11 hello")
			if mode == "missing" {
				query = `DELETE FROM users WHERE user_id=11`
				key = "notice_inactive_one"
			}
			if mode == "group" {
				msg.Chat = &tg.Chat{ID: -42, Type: "group"}
				key = "admin_processed"
			}
			if _, err := s.db.Exec(query); err != nil {
				t.Fatal(err)
			}
			a.handleMessage(msg)
			calls := bot.snapshot()
			if len(calls) != 1 || calls[0].chatID != fmt.Sprint(msg.Chat.ID) || calls[0].text != locale.Text(key, "ru", "id", "11") || strings.Contains(calls[0].text, "invalid-private") {
				t.Errorf("calls=%+v", calls)
			}
			if mode == "missing" {
				checkMigrationValue(t, s.db, `SELECT count(*) FROM users WHERE user_id=11`, 0)
			}
			checkDirectAudit(t, s, false)
		})
	}
}

func TestDirectNoticeAmbiguousDelivery(t *testing.T) {
	for _, response := range []string{
		`{"ok":false,"error_code":500,"description":"temporary","parameters":{"retry_after":1}}`,
		`{"ok":true,"result":null}`,
		`{"ok":true,"result":{"message_id":-1}}`,
		`{"ok":true,`,
	} {
		synctest.Test(t, func(t *testing.T) {
			a, s, bot := newNoticeTestApp(t)
			bot.onSend = func(id string, w http.ResponseWriter) bool {
				if id != "11" {
					return false
				}
				fmt.Fprint(w, response)
				return true
			}
			a.handleMessage(lastfmCommand(10, "/msg 11 hello"))
			calls := bot.snapshot()
			if len(calls) != 2 || calls[0].chatID != "11" || calls[1].chatID != "10" || calls[1].text != locale.Text("notice_unconfirmed_one", "en", "id", "11") {
				t.Errorf("response=%s calls=%+v", response, calls)
			}
			checkDirectAudit(t, s, false)
		})
	}
}

// Interrupt after Telegram confirmed delivery, but before handleUpdate returns.
// A cold start must not need a second successful finishUpdate or an in-memory receipt.
func TestDirectNoticeRestartAfterDelivery(t *testing.T) {
	for _, method := range []string{"sendMessage", "copyMessage"} {
		t.Run(method, func(t *testing.T) {
			a, s, bot := newNoticeTestApp(t)
			parent := a.ctx
			child, stop := context.WithCancel(parent)
			defer stop()
			a.ctx = child
			msg := lastfmCommand(10, "/msg 11 hi")
			if method == "copyMessage" {
				msg = lastfmCommand(10, "/msg 11")
				msg.ReplyToMessage = &tg.Message{MessageID: 42}
			}
			if ok, err := s.persistUpdate(parent, tg.Update{UpdateID: 37, Message: msg}); !ok || err != nil {
				t.Fatal(err)
			}
			u, ok, err := s.takePersistedUpdate(parent, false)
			if !ok || err != nil {
				t.Fatal(err)
			}
			bot.onSend = func(id string, _ http.ResponseWriter) bool {
				if id == "10" {
					stop()
				}
				return false
			}
			done := a.handleUpdate(u)
			if child.Err() == nil {
				t.Fatal("expected interruption during admin response")
			}
			calls := bot.snapshot()
			if len(calls) != 2 || calls[0].method != method || calls[0].chatID != "11" {
				t.Fatal(calls)
			}
			// Simulate process loss before the outer dispatcher's completion callback.
			if err = s.restorePersistedUpdates(parent); err != nil {
				t.Fatal(err)
			}
			if next, replay, err := s.takePersistedUpdate(parent, false); err != nil || replay || !done {
				t.Fatalf("done=%v replay=%v update=%d err=%v", done, replay, next.UpdateID, err)
			}
			checkDirectAudit(t, s, true)
			checkMigrationValue(t, s.db, `SELECT count(*) FROM telegram_updates WHERE update_id=37 AND status='done' AND length(payload)=0`, 1)
			if err = s.finishUpdate(parent, 37, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDirectNoticeAckOnAuditError(t *testing.T) {
	a, s, bot := newNoticeTestApp(t)
	if _, err := s.db.Exec(`CREATE TRIGGER broken_audit BEFORE INSERT ON admin_audit BEGIN SELECT RAISE(ABORT,'audit unavailable'); END;`); err != nil {
		t.Fatal(err)
	}
	u := tg.Update{UpdateID: 38, Message: lastfmCommand(10, "/msg 11 hi")}
	if _, err := s.persistUpdate(a.ctx, u); err != nil {
		t.Fatal(err)
	}
	if !a.handleUpdate(u) {
		t.Fatal("delivery should remain successful")
	}
	if calls := bot.snapshot(); len(calls) != 2 || calls[0].chatID != "11" {
		t.Fatal(calls)
	}
	checkDirectAudit(t, s, false)
	checkMigrationValue(t, s.db, `SELECT count(*) FROM telegram_updates WHERE update_id=38 AND status='done' AND length(payload)=0`, 1)
}
