package main

import (
	"bufio"
	"context"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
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
	if err := state.cleanup(context.Background(), cfg.CacheTTL); err != nil {
		log.Printf("Очистить старый кэш: %v", err)
	}
	telegramHTTP := telegram.RedactingClient{Client: &http.Client{
		Transport: telegram.DeadlineTransport{Base: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 0,
			IdleConnTimeout:       90 * time.Second,
		}, RequestLimit: telegramRequestTimeout, UploadLimit: telegramUploadTimeout, PollLimit: telegramPollTimeout},
	}, Secrets: []string{cfg.BotToken}}
	bot, err := connectTelegram(context.Background(), cfg, telegramHTTP, state)
	if err != nil {
		log.Fatalf("Не удалось подключиться к Telegram: %v", err)
	}
	if _, err := bot.Request(tgbotapi.DeleteWebhookConfig{DropPendingUpdates: cfg.DropPendingUpdates}); err != nil {
		log.Fatalf("Не удалось удалить webhook: %v", err)
	}
	log.Printf("Бот @%s запущен", bot.Self.UserName)
	adminIDs := make(map[int64]bool, len(cfg.AdminIDs))
	for id := range cfg.AdminIDs {
		adminIDs[id] = true
	}
	if records, adminErr := state.admins(context.Background()); adminErr == nil {
		for _, record := range records {
			adminIDs[record.UserID] = true
		}
	}
	registerBotCommands(bot, adminIDs, cfg.LastfmAPIKey != "")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	bot.Client = telegram.RetryClient{HTTPClient: bot.Client, Shutdown: ctx.Done()}
	startMediaMetricsRecorder(ctx, state)
	go state.runCleanup(ctx, cfg.CacheTTL, 10*time.Minute)
	application := newAppWithServices(ctx, bot, dl, state, cfg)
	application.pollStatus = &updatePollStatus{}
	dl.onCookieRetry = application.reportCookieRetry
	go dl.ytdlpVersion()
	application.startErrorReporter(ctx)
	application.startErrorDigest(ctx)
	application.startStatusMonitor(ctx)
	_ = startHTTPServer(ctx, application, cfg.HTTPAddr)
	application.startDiskMonitor(ctx)
	if cfg.CacheChatID != 0 {
		application.inline = newInlineService(state, cfg.CacheTTL)
		log.Printf("Inline-режим включён, cache-чат: %d", cfg.CacheChatID)
	} else {
		log.Print("CACHE_CHAT_ID/INLINE_CACHE_CHAT_ID не задан: inline-режим отключён")
	}
	if cfg.DropPendingUpdates {
		if err := state.discardPendingUpdates(ctx); err != nil {
			log.Fatalf("Сбросить локальную очередь Telegram updates: %v", err)
		}
	}
	if err := state.restorePersistedUpdates(ctx); err != nil {
		log.Fatalf("Восстановить незавершённые Telegram updates: %v", err)
	}
	dispatcher := newUpdateDispatcher(cfg.UpdateQueueSize)
	process := func(update tgbotapi.Update) {
		success := application.handleUpdate(update)
		application.pollStatus.finish(ctx, state, update.UpdateID, success)
	}
	var handlers sync.WaitGroup
	for i := 0; i < cfg.UpdateWorkers; i++ {
		handlers.Go(func() {
			for {
				key, job, ok := dispatcher.take()
				if !ok {
					return
				}
				process(job.update)
				dispatcher.done(key)
			}
		})
	}
	normalWake, priorityWake := make(chan struct{}, 1), make(chan struct{}, 1)
	handlers.Go(func() {
		defer dispatcher.close()
		feedPersistedUpdates(ctx, state, false, normalWake, func(update tgbotapi.Update) bool {
			return dispatcher.submit(ctx, update, nil)
		})
	})
	handlers.Go(func() {
		feedPersistedUpdates(ctx, state, true, priorityWake, func(update tgbotapi.Update) bool {
			process(update)
			return true
		})
	})
	startUpdatePoller(ctx, bot, state, application.pollStatus, func(update tgbotapi.Update) {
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
	finished := make(chan struct{})
	go func() { handlers.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(cfg.ShutdownTimeout):
		log.Printf("Не все обработчики успели завершиться за %s", cfg.ShutdownTimeout)
	}
	log.Print("Бот остановлен")
}

// A full in-memory queue must not block getUpdates: Telegram can put a cancel
// callback in a later poll. Use SQLite as the backlog and drain the two lanes independently.
func feedPersistedUpdates(ctx context.Context, state *store, priority bool, wake <-chan struct{}, deliver func(tgbotapi.Update) bool) {
	for ctx.Err() == nil {
		update, ok, err := state.takePersistedUpdate(ctx, priority)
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
		if !deliver(update) {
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
		for ctx.Err() == nil {
			updates, err := bot.GetUpdates(config)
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
func registerBotCommands(bot *tgbotapi.BotAPI, admins map[int64]bool, lastfm bool) {
	defaultScope := tgbotapi.NewBotCommandScopeDefault()
	if _, err := bot.Request(tgbotapi.NewSetMyCommands(botCommands(locale.Default, lastfm)...)); err != nil {
		log.Printf("Установить команды: %v", err)
	}
	for _, lang := range locale.Order {
		config := tgbotapi.NewSetMyCommandsWithScopeAndLanguage(defaultScope, lang, botCommands(lang, lastfm)...)
		if _, err := bot.Request(config); err != nil {
			log.Printf("Установить команды для языка %s: %v", lang, err)
		}
	}
	for adminID := range admins {
		registerChatCommands(bot, adminID, lastfm)
	}
}

func registerChatCommands(bot *tgbotapi.BotAPI, chatID int64, lastfm bool) {
	if bot == nil {
		return
	}
	scope := tgbotapi.NewBotCommandScopeChat(chatID)
	if _, err := bot.Request(tgbotapi.NewSetMyCommandsWithScope(scope, botCommands(locale.Default, lastfm)...)); err != nil {
		log.Printf("Установить команды %d: %v", chatID, err)
	}
	for _, lang := range locale.Order {
		config := tgbotapi.NewSetMyCommandsWithScopeAndLanguage(scope, lang, botCommands(lang, lastfm)...)
		if _, err := bot.Request(config); err != nil {
			log.Printf("Установить команды %d для языка %s: %v", chatID, lang, err)
		}
	}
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
	}
	if lastfm {
		commands = append(commands, tgbotapi.BotCommand{Command: "lastfm", Description: locale.Text("command_lastfm", lang)})
	}
	return append(commands,
		tgbotapi.BotCommand{Command: "notify", Description: locale.Text("command_notify", lang)},
		tgbotapi.BotCommand{Command: "id", Description: locale.Text("command_id", lang)})
}
