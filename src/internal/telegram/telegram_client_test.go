package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestSendTelegramRetriesSafeEdits(t *testing.T) {
	bot, calls := retryTestBot(t, "editMessageText", 2)
	previousSleep := telegramSleep
	telegramSleep = func(time.Duration) {}
	t.Cleanup(func() { telegramSleep = previousSleep })

	if _, err := Send(bot, tgbotapi.NewEditMessageText(10, 20, "updated")); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("edit attempts=%d, want 3", got)
	}
}

func TestSendTelegramDoesNotDuplicateUnsafeSend(t *testing.T) {
	bot, calls := retryTestBot(t, "sendMessage", 3)
	previousSleep := telegramSleep
	telegramSleep = func(time.Duration) {}
	t.Cleanup(func() { telegramSleep = previousSleep })

	if _, err := Send(bot, tgbotapi.NewMessage(10, "hello")); err == nil {
		t.Fatal("transient sendMessage error was hidden")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("sendMessage attempts=%d, want 1 to avoid duplicates", got)
	}
}

func TestTelegramRateLimitWaitObservesCancellation(t *testing.T) {
	for _, method := range []string{"editMessageMedia", "sendMediaGroup"} {
		for _, cancelDuringWait := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cancel=%t", method, cancelDuringWait), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					var attempts atomic.Int32
					const requestLimit, uploadLimit = 30 * time.Second, 30 * time.Minute
					handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if filepath.Base(r.URL.Path) == "getMe" {
							fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true}}`)
							return
						}
						wantLimit := requestLimit
						if method == "sendMediaGroup" {
							wantLimit = uploadLimit
						}
						if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) != wantLimit {
							t.Errorf("request deadline=%v, want %v from now", deadline, wantLimit)
						}
						if _, err := io.Copy(io.Discard, r.Body); err != nil {
							t.Error(err)
						}
						switch {
						case attempts.Add(1) == 1:
							fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"slow down","parameters":{"retry_after":30}}`)
						case method == "sendMediaGroup":
							fmt.Fprint(w, `{"ok":true,"result":[{"message_id":1},{"message_id":2}]}`)
						default:
							fmt.Fprint(w, `{"ok":true,"result":true}`)
						}
					})
					client := &http.Client{Transport: DeadlineTransport{Base: handlerClient{handler: handler}, RequestLimit: requestLimit, UploadLimit: uploadLimit}}
					bot, err := tgbotapi.NewBotAPIWithClient("token", "https://telegram.test/bot%s/%s", client)
					if err != nil {
						t.Fatal(err)
					}
					done := make(chan error, 1)
					started := time.Now()
					go func() {
						if method == "sendMediaGroup" {
							track := tgbotapi.NewInputMediaAudio(tgbotapi.FileBytes{Name: "test.mp3", Bytes: []byte("fixture")})
							_, err := SendMediaGroupContext(ctx, bot, tgbotapi.NewMediaGroup(10, []interface{}{track, track}))
							done <- err
							return
						}
						edit := tgbotapi.EditMessageMediaConfig{
							BaseEdit: tgbotapi.BaseEdit{InlineMessageID: "inline"},
							Media:    tgbotapi.NewInputMediaAudio(tgbotapi.FileID("cached")),
						}
						_, err := RequestContext(ctx, bot, edit)
						done <- err
					}()
					synctest.Wait()
					if got := attempts.Load(); got != 1 {
						t.Errorf("attempts before retry delay elapsed: %d, want 1", got)
					}
					if cancelDuringWait {
						cancel()
						if err := <-done; !errors.Is(err, context.Canceled) || attempts.Load() != 1 || time.Since(started) != 0 {
							t.Fatalf("err=%v attempts=%d elapsed=%v; want immediate cancel without retry", err, attempts.Load(), time.Since(started))
						}
					} else if err := <-done; err != nil || attempts.Load() != 2 || time.Since(started) < 30*time.Second {
						t.Fatalf("err=%v attempts=%d elapsed=%v; want successful retry after 30s", err, attempts.Load(), time.Since(started))
					}
				})
			})
		}
	}
}

func TestTelegramRetryAfterSupportsPointerError(t *testing.T) {
	err := &tgbotapi.Error{Code: http.StatusTooManyRequests, ResponseParameters: tgbotapi.ResponseParameters{RetryAfter: 2}}
	if !retryableTelegramResponse(err, false) {
		t.Fatal("429 response was not retryable")
	}
	delay := telegramRetryDelay(err, 0)
	if delay < 2*time.Second || delay >= 2250*time.Millisecond {
		t.Fatalf("retry delay=%s", delay)
	}
}

func TestMediaGroupFallbackOnlyForDefinitiveClientErrors(t *testing.T) {
	if CanFallbackToIndividual(fmt.Errorf("connection reset")) {
		t.Fatal("ambiguous transport failure could duplicate an album")
	}
	if !CanFallbackToIndividual(&tgbotapi.Error{Code: http.StatusBadRequest}) {
		t.Fatal("definitive bad request should allow individual fallback")
	}
	if CanFallbackToIndividual(&tgbotapi.Error{Code: http.StatusTooManyRequests}) {
		t.Fatal("rate limit should not immediately fan out to individual sends")
	}
}

func TestTelegramMediaMethodsUseUploadTimeout(t *testing.T) {
	for _, path := range []string{"/bottoken/sendAudio", "/bottoken/sendDocument", "/bottoken/sendMediaGroup"} {
		if !telegramMediaMethod(path) {
			t.Errorf("media method not recognized: %s", path)
		}
	}
	for _, path := range []string{"/bottoken/getUpdates", "/bottoken/sendMessage"} {
		if telegramMediaMethod(path) {
			t.Errorf("non-media method recognized: %s", path)
		}
	}
}

func TestTelegramHTTPClientRedactsSecrets(t *testing.T) {
	const secret = "123456:super-secret-token"
	client := RedactingClient{
		Client:  &http.Client{Transport: failingRoundTripper{secret: secret}},
		Secrets: []string{secret},
	}
	request, err := http.NewRequest(http.MethodPost, "https://telegram.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Do(request); err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("unredacted error=%v", err)
	}
}

type failingRoundTripper struct{ secret string }

func (t failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("request https://api.telegram.org/bot%s/getUpdates failed", t.secret)
}

func retryTestBot(t *testing.T, method string, failures int32) (*tgbotapi.BotAPI, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if filepath.Base(r.URL.Path) == "getMe" {
			fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot","username":"testbot"}}`)
			return
		}
		if filepath.Base(r.URL.Path) != method {
			t.Errorf("method=%q, want %q", filepath.Base(r.URL.Path), method)
		}
		if calls.Add(1) <= failures {
			fmt.Fprint(w, `{"ok":false,"error_code":500,"description":"temporary"}`)
			return
		}
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":10,"type":"private"}}}`)
	})
	bot, err := tgbotapi.NewBotAPIWithClient("token", "https://telegram.test/bot%s/%s", handlerClient{handler: handler})
	if err != nil {
		t.Fatal(err)
	}
	return bot, &calls
}

type handlerClient struct{ handler http.Handler }

func (c handlerClient) Do(req *http.Request) (*http.Response, error) {
	return c.RoundTrip(req)
}

func (c handlerClient) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	c.handler.ServeHTTP(w, req)
	return w.Result(), nil
}
