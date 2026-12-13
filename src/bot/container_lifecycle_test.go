package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"musicbot/src/internal/settings"
	"musicbot/src/internal/telegram"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestShutdownBudget(t *testing.T) {
	t.Setenv("BOT_TOKEN", "fixture")
	for _, v := range []string{"0", "0s", ".1ns", "-1s", "1m5", "invalid", "999999999999999999999s", "2562047h47m16.854775808s"} {
		t.Setenv("SHUTDOWN_TIMEOUT", v)
		if _, err := settings.Load(); err == nil {
			t.Errorf("accepted %q", v)
		}
	}
	for _, tc := range []struct {
		value        string
		budget, work time.Duration
	}{
		{"", 30 * time.Second, 25 * time.Second},
		{"1m15s", 75 * time.Second, time.Minute},
		{"+1.25s", 1250 * time.Millisecond, 2 * time.Second},
		{"1ns", time.Nanosecond, time.Second},
		{"500ms", 500 * time.Millisecond, time.Second},
	} {
		t.Setenv("SHUTDOWN_TIMEOUT", tc.value)
		cfg, err := settings.Load()
		if err != nil || cfg.ShutdownTimeout != tc.budget {
			t.Fatal(cfg.ShutdownTimeout, err)
		}
		synctest.Test(t, func(t *testing.T) {
			var handlers sync.WaitGroup
			start := time.Now()
			handlers.Go(func() { time.Sleep(tc.work) })
			defer handlers.Wait()
			waitForHandlers(&handlers, cfg.ShutdownTimeout)
			if got := time.Since(start); got != min(tc.work, tc.budget) {
				t.Fatalf("shutdown took %s", got)
			}
		})
	}
}

func TestLocalStartupDeadline(t *testing.T) {
	cfg := config{BotToken: "1:fixture", TelegramAPIURL: "http://telegram-bot-api:8081"}
	synctest.Test(t, func(t *testing.T) {
		servers := &fakeBotAPIServers{localDown: 29}
		start := time.Now()
		client := telegramClientFunc(func(r *http.Request) (*http.Response, error) {
			if servers.localDown == 0 {
				time.Sleep(29 * time.Second)
			}
			return servers.Do(r)
		})
		bot, err := connectLocalTelegram(t.Context(), cfg, client)
		if err != nil || bot == nil || time.Since(start) != 87*time.Second {
			t.Fatal(time.Since(start), err)
		}
	})
	for _, shutdown := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := 90 * time.Second
			cause := context.DeadlineExceeded
			if shutdown {
				want = time.Second
				cause = context.Canceled
				time.AfterFunc(want, cancel)
			}
			start := time.Now()
			client := telegramClientFunc(func(r *http.Request) (*http.Response, error) {
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-time.After(30 * time.Second):
					return nil, errors.New("request timeout")
				}
			})
			bot, err := connectLocalTelegram(ctx, cfg, client)
			if bot != nil || !errors.Is(err, cause) || time.Since(start) != want {
				t.Fatal(time.Since(start), err)
			}
		})
	}
}

func TestStartupMenuDoesNotGateReadiness(t *testing.T) {
	for _, mode := range []string{"failure", "timeout", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			a, _ := newMetricsTestApp(t)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var handlers sync.WaitGroup
				a.ctx = ctx
				a.pollStatus = &updatePollStatus{}
				calls := 0
				var menuErr error
				a.bot = &tg.BotAPI{Token: "fixture", Client: handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch filepath.Base(r.URL.Path) {
					case "getUpdates":
						if r.FormValue("timeout") == "60" {
							<-r.Context().Done()
							return
						}
						fmt.Fprint(w, `{"ok":true,"result":[]}`)
					case "setMyCommands":
						calls++
						if mode != "failure" {
							<-r.Context().Done()
							menuErr = r.Context().Err()
						}
						fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"fixture"}`)
					default:
						t.Error("unexpected request")
					}
				})}}
				a.bot.SetAPIEndpoint("https://telegram.test/bot%s/%s")
				if _, ok := a.health(ctx); ok {
					t.Fatal("ready before polling")
				}
				a.startPolling(ctx, &handlers, nil)
				synctest.Wait()
				if report, ok := a.health(ctx); !ok || calls == 0 {
					t.Fatal(report, calls)
				}
				if mode == "timeout" {
					time.Sleep(30 * time.Second)
					synctest.Wait()
				}
				cancel()
				handlers.Wait()
				if _, ok := a.health(t.Context()); ok {
					t.Fatal("ready after shutdown")
				}
				switch mode {
				case "failure":
					if calls != 3 {
						t.Fatalf("menu requests=%d", calls)
					}
				case "timeout":
					if calls != 1 || menuErr != context.DeadlineExceeded {
						t.Fatal(calls, menuErr)
					}
				case "shutdown":
					if calls != 1 || menuErr != context.Canceled {
						t.Fatal(calls, menuErr)
					}
				}
			})
		})
	}
}

func TestLocalStartupRetryBoundary(t *testing.T) {
	for _, delay := range []time.Duration{88 * time.Second, 89 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			attempts := 0
			client := telegramClientFunc(func(r *http.Request) (*http.Response, error) {
				attempts++
				time.Sleep(delay)
				return nil, errors.New("fixture")
			})
			_, err := connectLocalTelegram(t.Context(), config{TelegramAPIURL: "https://telegram.test"}, client)
			if attempts != 1 || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 90*time.Second {
				t.Fatal(attempts, err, time.Since(start))
			}
		})
	}
}

func TestStartupCancellation(t *testing.T) {
	for _, method := range []string{"logOut", "getMe", "deleteWebhook"} {
		t.Run(method, func(t *testing.T) {
			_, s := newMetricsTestApp(t)
			if _, err := s.persistUpdate(t.Context(), tg.Update{UpdateID: 7, Message: batchMessage("pending")}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			servers := &fakeBotAPIServers{}
			client := telegramClientFunc(func(r *http.Request) (*http.Response, error) {
				if ctx.Err() != nil {
					t.Error("request after cancellation")
				}
				if filepath.Base(r.URL.Path) == method {
					cancel()
					if r.Context().Err() == nil {
						t.Error("shutdown did not reach request")
					}
				}
				// A successful response may race cancellation.
				return servers.Do(r)
			})
			cfg := config{BotToken: "1:fixture", TelegramAPIURL: "http://telegram-bot-api:8081", DropPendingUpdates: true}
			if _, err := prepareStartup(ctx, cfg, client, s); err == nil || ctx.Err() == nil {
				t.Fatal(err)
			}
			if pending, err := s.pendingUpdates(t.Context()); err != nil || len(pending) != 1 {
				t.Fatal(pending, err)
			}
		})
	}
}

func TestStartupRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		client := handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"limited","parameters":{"retry_after":3600}}`)
		})}
		if _, err := connectLocalTelegram(t.Context(), config{TelegramAPIURL: "https://telegram.test"}, client); err == nil {
			t.Fatal("accepted 429")
		}
		bot := &tg.BotAPI{Client: telegram.RetryClient{HTTPClient: client, Shutdown: t.Context().Done()}}
		bot.SetAPIEndpoint("https://telegram.test/bot%s/%s")
		a := &app{bot: bot}
		a.registerBotCommands(t.Context())
		if calls != 2 || time.Since(start) != 0 {
			t.Fatal(calls, time.Since(start))
		}
	})
}

func TestStartupMenuOverlapsAdminChanges(t *testing.T) {
	a, s := newMetricsTestApp(t)
	a.cfg.AdminIDs = map[int64]bool{10: true}
	if _, err := s.addAdmin(a.ctx, 20, 10); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var menus []string
	a.bot = &tg.BotAPI{Client: handlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if filepath.Base(r.URL.Path) == "sendMessage" {
			fmt.Fprint(w, `{"ok":true,"result":{}}`)
			return
		}
		var scope tg.BotCommandScope
		if err := json.Unmarshal([]byte(r.FormValue("scope")), &scope); err != nil {
			t.Error(err)
		}
		if scope.ChatID == 20 {
			menus = append(menus, r.FormValue("commands"))
			if len(menus) == 1 {
				close(started)
				<-release
			}
		}
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	})}}
	a.bot.SetAPIEndpoint("https://telegram.test/bot%s/%s")
	done := make(chan struct{})
	go func() { defer close(done); a.registerBotCommands(t.Context()) }()
	select {
	case <-started:
	case <-done:
		t.Fatal("missing startup chat scope")
	}
	for _, cmd := range []string{"/deladmin 20", "/addadmin 20", "/deladmin 20"} {
		a.handleAdminCommand(lastfmCommand(10, cmd))
	}
	close(release)
	<-done
	if a.isAdmin(20) || len(menus) != 12 {
		t.Fatal("unexpected final role or scope count", len(menus))
	}
	// The first default write and final localized writes are from startup.
	if menus[0] != menus[1] || menus[10] != menus[2] || menus[11] != menus[3] {
		t.Fatal("stale startup menu")
	}
	for i := 4; i < 10; i++ {
		if menus[i] != menus[i-3] {
			t.Fatal("role-dependent menu")
		}
	}
}
