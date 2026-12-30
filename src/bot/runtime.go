package main

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"musicbot/src/internal/locale"
	"musicbot/src/internal/settings"
	"musicbot/src/internal/telegram"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const (
	telegramRequestTimeout = 30 * time.Second
	telegramUploadTimeout  = 30 * time.Minute
	telegramPollTimeout    = 75 * time.Second
	telegramPollFreshness  = telegramPollTimeout + 15*time.Second
)

func loadEnv(path string) error {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || os.Getenv(strings.TrimSpace(key)) != "" {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), "\"'")
		if err := os.Setenv(strings.TrimSpace(key), value); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(buildVersion())
		return
	}
	log.SetOutput(diagnosticWriter{os.Stderr})
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
	if err := loadEnv(".env"); err != nil {
		log.Fatalf("Не удалось прочитать .env: %v", err)
	}
	if os.Getenv("LOG_FORMAT") == "json" {
		handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
		slog.SetDefault(slog.New(handler))
		log.SetFlags(0)
		log.SetOutput(diagnosticWriter{slogWriter{}})
	}
	cfg, err := settings.Load()
	if err != nil {
		log.Fatal(err)
	}
	if cfg.YandexProxy != nil {
		yandexProxy.Store(cfg.YandexProxy)
		log.Printf("Яндекс Музыка читается через прокси %s://%s", cfg.YandexProxy.Scheme, cfg.YandexProxy.Host)
	}

	dl, err := newDownloader(cfg.DownloadDir, cfg.MaxFileSize)
	if err != nil {
		log.Fatal(err)
	}
	if err := checkPersistentPath(cfg.DatabasePath); err != nil {
		log.Fatal(err)
	}
	clearAbandonedSessions(dl.downloadDir)
	sessions, err := createSessionRoot(dl.downloadDir)
	if err != nil {
		log.Fatalf("Временные сессии: %v", err)
	}
	defer sessions.Close()
	dl.downloadDir = sessions.Name()
	dl.maxPlaylistTracks = cfg.MaxPlaylistTracks
	dl.ytdlpSleepRequests = cfg.YTDLPSleepRequests
	dl.ytdlpFragments = cfg.YTDLPFragments
	dl.youtubeMP3Stream = cfg.YouTubeMP3Stream
	dl.youtubeClients = cfg.YTDLPYouTubeClients
	dl.youtubeCookieClients = cfg.YTDLPYouTubeCookieClients
	dl.yandexProxy = cfg.YandexProxy
	dl.yandexFallbackProxy = cfg.YandexFallbackProxy
	dl.yandexSingleProxy = cfg.YandexSingleProxy
	dl.vkProxy = cfg.VKProxy
	dl.vkSingleSleepMS = cfg.VKSingleSleepMS
	if dl.potProviderURL = cfg.YTDLPPOTProviderURL; dl.potProviderURL != "" {
		// yt-dlp refuses to start with a missing --plugin-dirs folder; without the image's folder
		// the plugin must sit in one of yt-dlp's default plugin folders.
		if info, err := os.Stat(ytdlpPluginDir); err == nil && info.IsDir() {
			dl.pluginDir = ytdlpPluginDir
		} else {
			log.Printf("Папки плагинов yt-dlp %s нет: плагин bgutil ищется в папках yt-dlp по умолчанию", ytdlpPluginDir)
		}
	}
	state, err := openStore(cfg.DatabasePath)
	if err != nil {
		log.Fatalf("Не удалось открыть SQLite: %v", err)
	}
	defer state.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	telegramHTTP := telegram.RedactingClient{Client: &http.Client{
		Transport: telegram.DeadlineTransport{Base: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 0,
			IdleConnTimeout:       90 * time.Second,
		}, RequestLimit: telegramRequestTimeout, UploadLimit: telegramUploadTimeout, PollLimit: telegramPollTimeout},
	}, Secrets: []string{cfg.BotToken}}
	bot, err := prepareStartup(ctx, cfg, telegramHTTP, state)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("Бот @%s запущен", bot.Self.UserName)
	// Startup requests follow SIGTERM. Deliveries retain their own cancellation
	// and confirmation semantics, including after shutdown has begun.
	bot.Client = telegram.RetryClient{HTTPClient: telegramHTTP, Shutdown: ctx.Done()}
	application := newAppWithServices(ctx, bot, dl, state, cfg)
	application.pollStatus = &updatePollStatus{}
	dl.onCookieRetry = application.reportCookieRetry
	if cfg.YouTubeMP3Split && runtime.GOMAXPROCS(0) >= 2 && runtime.NumCPU() >= 2 {
		dl.canSplitMP3 = application.canSplitMP3
	}
	if cfg.CacheChatID != 0 {
		application.inline = newInlineService(state, cfg.CacheTTL)
		log.Printf("Inline-режим включён, cache-чат: %d", cfg.CacheChatID)
	} else {
		log.Print("CACHE_CHAT_ID/INLINE_CACHE_CHAT_ID не задан: inline-режим отключён")
	}
	if ctx.Err() != nil {
		return
	}
	startMediaMetricsRecorder(ctx, state)
	go state.runCleanup(ctx, cfg.CacheTTL, 10*time.Minute)
	go dl.ytdlpVersion(ctx)
	application.startErrorReporter(ctx)
	application.startErrorDigest(ctx)
	application.startStatusMonitor(ctx)
	_ = startHTTPServer(ctx, application, cfg.HTTPAddr)
	application.startDiskMonitor(ctx)
	if ctx.Err() != nil {
		return
	}
	dispatcher := newUpdateDispatcher(cfg.UpdateQueueSize)
	dispatcher.downloading = application.isDownloading
	process := func(job dispatchJob) {
		success := application.handleJob(job)
		application.pollStatus.finish(ctx, state, job.update.UpdateID, success)
	}
	var handlers sync.WaitGroup
	for i := 0; i < cfg.UpdateWorkers; i++ {
		handlers.Go(func() {
			for {
				key, job, ok := dispatcher.take()
				if !ok {
					return
				}
				process(job)
				dispatcher.done(key)
			}
		})
	}
	normalWake, priorityWake := make(chan struct{}, 1), make(chan struct{}, 1)
	handlers.Go(func() {
		defer dispatcher.close()
		feedPersistedUpdates(ctx, state, false, normalWake, func(job dispatchJob) bool {
			return dispatcher.submit(ctx, job)
		})
	})
	handlers.Go(func() {
		feedPersistedUpdates(ctx, state, true, priorityWake, func(job dispatchJob) bool {
			process(job)
			return true
		})
	})
	application.startPolling(ctx, &handlers, func(update tgbotapi.Update) {
		wake := normalWake
		if priorityUpdate(update) {
			wake = priorityWake
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	<-ctx.Done()
	waitForHandlers(&handlers, cfg.ShutdownTimeout)
	log.Print("Бот остановлен")
}

// Finish all blocking setup before launching services or exposing readiness.
func prepareStartup(ctx context.Context, cfg config, client tgbotapi.HTTPClient, state *store) (*tgbotapi.BotAPI, error) {
	if err := state.cleanup(ctx, cfg.CacheTTL); err != nil {
		log.Printf("Очистить старый кэш: %v", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bot, err := connectTelegram(ctx, cfg, client, state)
	if err != nil {
		return nil, fmt.Errorf("Не удалось подключиться к Telegram: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := bot.Request(tgbotapi.DeleteWebhookConfig{DropPendingUpdates: cfg.DropPendingUpdates}); err != nil {
		return nil, fmt.Errorf("Не удалось удалить webhook: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.DropPendingUpdates {
		if err := state.discardPendingUpdates(ctx); err != nil {
			return nil, fmt.Errorf("Сбросить локальную очередь Telegram updates: %w", err)
		}
	}
	if err := state.restorePersistedUpdates(ctx); err != nil {
		return nil, fmt.Errorf("Восстановить незавершённые Telegram updates: %w", err)
	}
	return bot, ctx.Err()
}

func (a *app) startPolling(ctx context.Context, handlers *sync.WaitGroup, notify func(tgbotapi.Update)) {
	if ctx.Err() != nil {
		return
	}
	pollDone := startUpdatePoller(ctx, a.bot, a.store, a.pollStatus, notify)
	handlers.Go(func() { <-pollDone })
	handlers.Go(func() { a.registerBotCommands(ctx) })
}

func waitForHandlers(handlers *sync.WaitGroup, timeout time.Duration) {
	finished := make(chan struct{})
	go func() { handlers.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(timeout):
		log.Printf("Не все обработчики успели завершиться за %s", timeout)
	}
}

// A full in-memory queue must not block getUpdates: Telegram can put a cancel
// callback in a later poll. Use SQLite as the backlog and drain the two lanes independently.
func feedPersistedUpdates(ctx context.Context, state *store, priority bool, wake <-chan struct{}, deliver func(dispatchJob) bool) {
	for ctx.Err() == nil {
		job, ok, err := state.takeDispatchJob(ctx, priority)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("Прочитать очередь Telegram updates: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if !ok {
			select {
			case <-wake:
				continue
			case <-ctx.Done():
				return
			}
		}
		if !deliver(job) {
			return
		}
	}
}

type updatePollStatus struct {
	lastSuccess   atomic.Pointer[time.Time]
	persistFailed atomic.Bool
	finishing     atomic.Int64
}

func (s *updatePollStatus) healthy(now time.Time) bool {
	last := s.lastSuccess.Load()
	return !s.persistFailed.Load() && s.finishing.Load() == 0 && last != nil && now.Sub(*last) < telegramPollFreshness
}

// Do not dispatch an already handled update again just because its final
// status could not be committed. Retry the acknowledgement, not the handler.
func (s *updatePollStatus) finish(ctx context.Context, state *store, id int, success bool) {
	failed := false
	for {
		write, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := state.finishUpdate(write, id, success)
		cancel()
		if err == nil {
			if failed {
				s.finishing.Add(-1)
			}
			return
		}
		if !failed {
			s.finishing.Add(1)
			failed = true
			log.Printf("Завершить сохранённый update %d: %v", id, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func startUpdatePoller(ctx context.Context, bot *tgbotapi.BotAPI, state *store, status *updatePollStatus, notify func(tgbotapi.Update)) <-chan struct{} {
	done := make(chan struct{})
	config := tgbotapi.UpdateConfig{
		// The first successful poll should make readiness visible without waiting
		// a full long-poll interval on an idle bot.
		AllowedUpdates: []string{
			tgbotapi.UpdateTypeMessage,
			tgbotapi.UpdateTypeCallbackQuery,
			tgbotapi.UpdateTypeInlineQuery,
			tgbotapi.UpdateTypeChosenInlineResult,
		},
	}
	go func() {
		defer close(done)
		defer status.lastSuccess.Store(nil)
		poller := *bot
		poller.Client = telegram.ClientWithContext(ctx, bot.Client)
		for ctx.Err() == nil {
			updates, err := poller.GetUpdates(config)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				status.lastSuccess.Store(nil)
				log.Printf("Получить Telegram updates: %v", err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(3 * time.Second):
				}
				continue
			}
			config.Timeout = 60
			for _, update := range updates {
				inserted, err := state.persistUpdate(ctx, update)
				if err != nil {
					status.persistFailed.Store(true)
					log.Printf("Сохранить Telegram update %d: %v", update.UpdateID, err)
					break
				}
				status.persistFailed.Store(false)
				config.Offset = update.UpdateID + 1
				if inserted && notify != nil {
					notify(update)
				}
			}
			if status.persistFailed.Load() {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				continue
			}
			now := time.Now()
			status.lastSuccess.Store(&now)
		}
	}()
	return done
}

type slogWriter struct{}

func (slogWriter) Write(p []byte) (int, error) {
	slog.Info(string(p))
	return len(p), nil
}

// registerBotCommands publishes the command menu. /lastfm is listed only when LASTFM_API_KEY is
// set; admin commands are never listed, but admins get the same per-chat menu so that a chat
// scope left over from an older release is overwritten.
func (a *app) registerBotCommands(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, telegramRequestTimeout)
	defer cancel()
	if !a.registerCommandScope(ctx, tgbotapi.NewBotCommandScopeDefault()) {
		return
	}
	for _, id := range a.administratorIDs(ctx) {
		if !a.registerCommandScope(ctx, tgbotapi.NewBotCommandScopeChat(id)) {
			return
		}
	}
}

func (a *app) registerChatCommands(id int64) {
	ctx, cancel := context.WithTimeout(a.ctx, telegramRequestTimeout)
	defer cancel()
	a.registerCommandScope(ctx, tgbotapi.NewBotCommandScopeChat(id))
}

// Startup, addition and removal deliberately write identical public menus.
// A stale snapshot can repeat a write, but can neither change it nor grant access.
func (a *app) registerCommandScope(ctx context.Context, scope tgbotapi.BotCommandScope) bool {
	if a.bot == nil {
		return false
	}
	for _, lang := range append([]string{""}, locale.Order...) {
		if ctx.Err() != nil {
			return false
		}
		commands := botCommands(firstNonEmpty(lang, locale.Default), a.cfg.LastfmAPIKey != "")
		config := tgbotapi.NewSetMyCommandsWithScopeAndLanguage(scope, lang, commands...)
		if _, err := telegram.RequestContext(ctx, a.bot, config); err != nil {
			log.Printf("Установить команды (чат %d, язык %q): %v", scope.ChatID, lang, err)
			if apiErr, ok := telegram.APIError(err); ok && apiErr.RetryAfter > 0 {
				return false
			}
		}
	}
	return ctx.Err() == nil
}

func botCommands(lang string, lastfm bool) []tgbotapi.BotCommand {
	commands := []tgbotapi.BotCommand{
		{Command: "start", Description: locale.Text("command_start", lang)},
		{Command: "help", Description: locale.Text("command_help", lang)},
		{Command: "language", Description: locale.Text("command_language", lang)},
		{Command: "settings", Description: locale.Text("command_settings", lang)},
		{Command: "history", Description: locale.Text("command_history", lang)},
		{Command: "export", Description: locale.Text("command_export", lang)},
		{Command: "cover", Description: locale.Text("command_cover", lang)},
		{Command: "edit", Description: locale.Text("command_edit", lang)},
	}
	if lastfm {
		commands = append(commands, tgbotapi.BotCommand{Command: "lastfm", Description: locale.Text("command_lastfm", lang)})
	}
	return append(commands,
		tgbotapi.BotCommand{Command: "notify", Description: locale.Text("command_notify", lang)},
		tgbotapi.BotCommand{Command: "id", Description: locale.Text("command_id", lang)})
}

// Sample at admission. A new job never interrupts an encode in progress.
func (a *app) canSplitMP3() bool {
	active, waiting, _ := a.downloads.Snapshot()
	if active != 1 || waiting != 0 {
		return false
	}
	archive, queued, _ := a.archives.Snapshot()
	return archive == 0 && queued == 0
}
