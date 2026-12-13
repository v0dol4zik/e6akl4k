package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const telegramMaxAttempts = 3

var telegramSleep = time.Sleep

type DeadlineTransport struct {
	Base         http.RoundTripper
	RequestLimit time.Duration
	UploadLimit  time.Duration
	PollLimit    time.Duration
}

type RedactingClient struct {
	Client  *http.Client
	Secrets []string
}

func (c RedactingClient) Do(request *http.Request) (*http.Response, error) {
	response, err := c.Client.Do(request)
	if err == nil {
		return response, nil
	}
	message := err.Error()
	for _, secret := range c.Secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	return nil, errors.New(message)
}

func (t DeadlineTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	limit := t.RequestLimit
	if strings.HasSuffix(request.URL.Path, "/getUpdates") {
		limit = t.PollLimit
	} else if strings.HasPrefix(request.Header.Get("Content-Type"), "multipart/form-data") || telegramMediaMethod(request.URL.Path) {
		limit = t.UploadLimit
	}
	ctx, cancel := context.WithTimeout(request.Context(), limit)
	response, err := t.Base.RoundTrip(request.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	response.Body = &cancelOnClose{ReadCloser: response.Body, cancel: cancel}
	return response, nil
}

func telegramMediaMethod(path string) bool {
	for _, method := range []string{"/sendAudio", "/sendDocument", "/sendMediaGroup"} {
		if strings.HasSuffix(path, method) {
			return true
		}
	}
	return false
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body *cancelOnClose) Close() error {
	err := body.ReadCloser.Close()
	body.cancel()
	return err
}

// The upstream API does not expose a request context. Copy its configuration
// for this call so a cancellation never affects another request on the bot.
type requestClient struct {
	ctx  context.Context
	base tgbotapi.HTTPClient
}

func (c requestClient) Do(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	} // unblock the multipart pipe on early exit
	resp, err := c.base.Do(req.WithContext(c.ctx))
	if err != nil || !strings.HasPrefix(req.Header.Get("Content-Type"), "multipart/form-data") {
		return resp, err
	}
	return checkUploadResponse(resp)
}

// An album returns at most ten messages of metadata, not the uploaded files.
const maxUploadResponseBytes = 1 << 20

var errUploadResponseTooLarge = errors.New("Telegram upload response exceeds size limit")

// telegram-bot-api v5.5.1 UploadFiles drops ErrorCode when constructing
// Error. Only a complete Telegram rejection is authoritative, not HTTP status.
func checkUploadResponse(resp *http.Response) (*http.Response, error) {
	defer resp.Body.Close() // original body; the SDK owns the replay on success
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxUploadResponseBytes+1))
	if len(data) > maxUploadResponseBytes {
		return nil, errUploadResponseTooLarge
	}
	if err != nil {
		return nil, err
	}
	var reply struct {
		tgbotapi.APIResponse
		OK *bool `json:"ok"` // distinguish explicit false from missing/null
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return nil, err
	}
	if reply.OK != nil && *reply.OK {
		resp.Body = io.NopCloser(bytes.NewReader(data))
		return resp, nil
	}
	if reply.OK == nil || reply.ErrorCode == 0 || len(reply.Result) != 0 {
		return nil, errors.New("incomplete Telegram upload rejection")
	}
	apiErr := &tgbotapi.Error{Code: reply.ErrorCode, Message: reply.Description}
	if reply.Parameters != nil {
		apiErr.ResponseParameters = *reply.Parameters
	}
	return nil, apiErr
}

func botWithContext(ctx context.Context, bot *tgbotapi.BotAPI) *tgbotapi.BotAPI {
	copy := *bot
	copy.Client = requestClient{ctx: ctx, base: bot.Client}
	return &copy
}

func waitRetry(ctx context.Context, delay time.Duration) error {
	if ctx.Done() == nil {
		telegramSleep(delay)
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func Send(bot *tgbotapi.BotAPI, config tgbotapi.Chattable) (tgbotapi.Message, error) {
	return SendContext(context.Background(), bot, config)
}

func SendContext(ctx context.Context, bot *tgbotapi.BotAPI, config tgbotapi.Chattable) (tgbotapi.Message, error) {
	var message tgbotapi.Message
	var err error
	bot = botWithContext(ctx, bot)
	for attempt := 0; attempt < telegramMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return message, err
		}
		message, err = bot.Send(config)
		if err != nil && ctx.Err() != nil {
			return message, ctx.Err()
		}
		if !retryableTelegramResponse(err, safeTelegramRetry(config)) || attempt+1 == telegramMaxAttempts {
			return message, err
		}
		if err := waitRetry(ctx, telegramRetryDelay(err, attempt)); err != nil {
			return message, err
		}
	}
	return message, err
}

func Request(bot *tgbotapi.BotAPI, config tgbotapi.Chattable) (*tgbotapi.APIResponse, error) {
	return RequestContext(context.Background(), bot, config)
}

func RequestContext(ctx context.Context, bot *tgbotapi.BotAPI, config tgbotapi.Chattable) (*tgbotapi.APIResponse, error) {
	var response *tgbotapi.APIResponse
	var err error
	bot = botWithContext(ctx, bot)
	for attempt := 0; attempt < telegramMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return response, err
		}
		response, err = bot.Request(config)
		if err != nil && ctx.Err() != nil {
			return response, ctx.Err()
		}
		if !retryableTelegramResponse(err, true) || attempt+1 == telegramMaxAttempts {
			return response, err
		}
		if err := waitRetry(ctx, telegramRetryDelay(err, attempt)); err != nil {
			return response, err
		}
	}
	return response, err
}

func SendMediaGroupContext(ctx context.Context, bot *tgbotapi.BotAPI, config tgbotapi.MediaGroupConfig) ([]tgbotapi.Message, error) {
	var messages []tgbotapi.Message
	var err error
	bot = botWithContext(ctx, bot)
	for attempt := 0; attempt < telegramMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return messages, err
		}
		messages, err = bot.SendMediaGroup(config)
		if err != nil && ctx.Err() != nil {
			return messages, ctx.Err()
		}
		// A 429 response means Telegram rejected the request, so retrying cannot
		// duplicate a delivered album. A transport/5xx failure is ambiguous.
		if !retryableTelegramResponse(err, false) || attempt+1 == telegramMaxAttempts {
			return messages, err
		}
		if err := waitRetry(ctx, telegramRetryDelay(err, attempt)); err != nil {
			return messages, err
		}
	}
	return messages, err
}

func CanFallbackToIndividual(err error) bool {
	apiErr, ok := APIError(err)
	return ok && apiErr.Code >= 400 && apiErr.Code < 500 && apiErr.Code != http.StatusTooManyRequests
}

func retryableTelegramResponse(err error, retryTransient bool) bool {
	apiErr, ok := APIError(err)
	if !ok {
		return retryTransient && err != nil && !errors.Is(err, errUploadResponseTooLarge)
	}
	return apiErr.RetryAfter > 0 || retryTransient && apiErr.Code >= 500
}

func APIError(err error) (tgbotapi.Error, bool) {
	var pointer *tgbotapi.Error
	if errors.As(err, &pointer) && pointer != nil {
		return *pointer, true
	}
	var value tgbotapi.Error
	if errors.As(err, &value) {
		return value, true
	}
	return tgbotapi.Error{}, false
}

func safeTelegramRetry(config tgbotapi.Chattable) bool {
	switch config.(type) {
	case tgbotapi.EditMessageTextConfig,
		tgbotapi.EditMessageCaptionConfig,
		tgbotapi.EditMessageMediaConfig,
		tgbotapi.CallbackConfig:
		return true
	default:
		// A lost response to sendMessage/sendAudio/sendDocument may still mean
		// that Telegram delivered it. Retrying could create a duplicate.
		return false
	}
}

func telegramRetryDelay(err error, attempt int) time.Duration {
	if apiErr, ok := APIError(err); ok && apiErr.RetryAfter > 0 {
		delay := time.Duration(apiErr.RetryAfter) * time.Second
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
		return delay + time.Duration(rand.IntN(250))*time.Millisecond
	}
	return time.Duration(1<<attempt)*time.Second + time.Duration(rand.IntN(250))*time.Millisecond
}
