package main

import (
	"context"
	"fmt"
	"html"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"musicbot/src/internal/locale"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func (a *app) isOwner(userID int64) bool { return a.cfg.AdminIDs[userID] }

func (a *app) isAdmin(userID int64) bool {
	if a.isOwner(userID) {
		return true
	}
	return a.store != nil && a.store.isDynamicAdmin(a.ctx, userID)
}

func (a *app) administratorIDs(ctx context.Context) []int64 {
	set := make(map[int64]bool, len(a.cfg.AdminIDs))
	for id := range a.cfg.AdminIDs {
		set[id] = true
	}
	if a.store != nil {
		if records, err := a.store.admins(ctx); err != nil {
			if ctx.Err() == nil {
				log.Printf("Получить список администраторов: %v", err)
			}
		} else {
			for _, record := range records {
				set[record.UserID] = true
			}
		}
	}
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func updateUser(update tgbotapi.Update) *tgbotapi.User {
	switch {
	case update.Message != nil:
		return update.Message.From
	case update.CallbackQuery != nil:
		return update.CallbackQuery.From
	case update.InlineQuery != nil:
		return update.InlineQuery.From
	case update.ChosenInlineResult != nil:
		return update.ChosenInlineResult.From
	default:
		return nil
	}
}

func (a *app) observeTelegramUsers(update tgbotapi.Update) {
	if a.store == nil {
		return
	}
	seen := make(map[int64]bool)
	add := func(user *tgbotapi.User) {
		if user == nil || user.ID <= 0 || seen[user.ID] {
			return
		}
		seen[user.ID] = true
		if err := a.store.observeTelegramUser(a.ctx, user); err != nil {
			log.Printf("Сохранить Telegram username пользователя %d: %v", user.ID, err)
		}
	}
	addMessage := func(message *tgbotapi.Message) {
		if message == nil {
			return
		}
		add(message.From)
		add(message.ForwardFrom)
		add(message.LeftChatMember)
		for index := range message.NewChatMembers {
			add(&message.NewChatMembers[index])
		}
		for _, entity := range message.Entities {
			add(entity.User)
		}
		for _, entity := range message.CaptionEntities {
			add(entity.User)
		}
		if message.ReplyToMessage != nil {
			add(message.ReplyToMessage.From)
			add(message.ReplyToMessage.ForwardFrom)
		}
	}
	add(updateUser(update))
	addMessage(update.Message)
	if update.CallbackQuery != nil {
		addMessage(update.CallbackQuery.Message)
	}
}

// adminUsage escapes a usage line: placeholders such as <tg_id> would otherwise be read as
// HTML tags and Telegram would refuse the whole message.
func adminUsage(lang, usage string) string {
	return locale.Text("admin_usage", lang, "usage", html.EscapeString(usage))
}

func parseAdminTarget(arguments string) (int64, string, bool) {
	fields := strings.Fields(arguments)
	if len(fields) == 0 {
		return 0, "", false
	}
	id, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || id <= 0 {
		return 0, "", false
	}
	return id, strings.TrimSpace(strings.TrimPrefix(arguments, fields[0])), true
}

func inOwnPrivateChat(message *tgbotapi.Message, userID int64) bool {
	return message != nil && message.Chat != nil && message.Chat.IsPrivate() && message.Chat.ID == userID
}

func (a *app) requireAdmin(message *tgbotapi.Message, owner bool) bool {
	allowed := a.isAdmin(message.From.ID)
	if owner {
		allowed = a.isOwner(message.From.ID)
	}
	if !allowed {
		a.sendText(message.Chat.ID, locale.Text("admin_forbidden", a.langOrDefault(message.From.ID)), "", nil)
		return false
	}
	if inOwnPrivateChat(message, message.From.ID) {
		return true
	}
	// These actions do not require a preview. Keep them available, but never
	// publish their outcome (including mute state and database errors).
	switch strings.ToLower(message.Command()) {
	case "addadmin", "deladmin", "msg":
		return true
	}
	a.sendText(message.Chat.ID, locale.Text("personal_private_only", a.langOrDefault(message.From.ID)), "", nil)
	return false
}

func (a *app) adminResult(message *tgbotapi.Message, key string, args ...string) {
	lang := a.langOrDefault(message.From.ID)
	if !inOwnPrivateChat(message, message.From.ID) {
		a.sendText(message.Chat.ID, locale.Text("admin_processed", lang), "", nil)
		return
	}
	a.sendText(message.Chat.ID, locale.Text(key, lang, args...), "HTML", nil)
}

func (a *app) handleAdminCommand(message *tgbotapi.Message) bool {
	if message == nil || message.From == nil || message.Chat == nil {
		return false
	}
	command := strings.ToLower(message.Command())
	lang := a.langOrDefault(message.From.ID)
	switch command {
	case "id":
		fields := strings.Fields(message.CommandArguments())
		if len(fields) == 0 {
			a.sendText(message.Chat.ID, locale.Text("admin_id_reply", lang, "id", strconv.FormatInt(message.From.ID, 10)), "HTML", nil)
			return true
		}
		if !a.requireAdmin(message, false) {
			return true
		}
		username, valid := normalizeTelegramUsername(fields[0])
		if len(fields) != 1 || !valid {
			a.sendText(message.Chat.ID, adminUsage(lang, "/id [@username]"), "HTML", nil)
			return true
		}
		if !a.allowUserRequest(message.Chat.ID, message.From.ID, lang) {
			return true
		}
		if a.store == nil {
			a.sendText(message.Chat.ID, locale.Text("id_lookup_unknown", lang, "username", html.EscapeString("@"+username)), "HTML", nil)
			return true
		}
		userID, found, err := a.store.telegramUserIDByUsername(a.ctx, username)
		if err != nil {
			log.Printf("Ошибка поиска Telegram ID: %v", err)
			a.sendText(message.Chat.ID, locale.Text("id_lookup_error", lang), "", nil)
			return true
		}
		if !found {
			a.sendText(message.Chat.ID, locale.Text("id_lookup_unknown", lang, "username", html.EscapeString("@"+username)), "HTML", nil)
			return true
		}
		a.sendText(message.Chat.ID, locale.Text("id_lookup_reply", lang, "username", html.EscapeString("@"+username), "id", strconv.FormatInt(userID, 10)), "HTML", nil)
		return true
	case "stats":
		a.handleAdminStats(message)
		return true
	case "status", "jobs":
		a.handleAdminStatus(message)
		return true
	case "perf":
		a.handleAdminPerf(message)
		return true
	case "log":
		a.handleAdminDownloadLog(message)
		return true
	case "addadmin", "deladmin", "admins", "userinfo", "adminlog", "msgall", "msg":
		// handled below
	default:
		return false
	}
	if a.store == nil {
		return true
	}
	ownerOnly := command == "addadmin" || command == "deladmin"
	if !a.requireAdmin(message, ownerOnly) {
		return true
	}

	switch command {
	case "addadmin":
		target, _, ok := parseAdminTarget(message.CommandArguments())
		if !ok {
			a.sendText(message.Chat.ID, adminUsage(lang, "/addadmin <tg_id>"), "HTML", nil)
			return true
		}
		if a.isOwner(target) {
			a.adminNoChange(message, target)
			return true
		}
		changed, err := a.store.addAdmin(a.ctx, target, message.From.ID)
		if err != nil {
			a.adminStoreError(message, err)
			return true
		}
		if changed {
			a.store.audit(a.ctx, message.From.ID, "addadmin", target, "")
			a.registerChatCommands(target)
			a.adminDone(message, "addadmin", target)
		} else {
			a.adminNoChange(message, target)
		}
	case "deladmin":
		target, _, ok := parseAdminTarget(message.CommandArguments())
		if !ok {
			a.sendText(message.Chat.ID, adminUsage(lang, "/deladmin <tg_id>"), "HTML", nil)
			return true
		}
		if a.isOwner(target) {
			a.adminResult(message, "admin_protected")
			return true
		}
		changed, err := a.store.deleteAdmin(a.ctx, target)
		if err != nil {
			a.adminStoreError(message, err)
			return true
		}
		if changed {
			a.store.audit(a.ctx, message.From.ID, "deladmin", target, "")
			a.registerChatCommands(target)
			a.adminDone(message, "deladmin", target)
		} else {
			a.adminNoChange(message, target)
		}
	case "msgall":
		a.handleBroadcastCommand(message, lang)
	case "msg":
		a.handleDirectNoticeCommand(message, lang)
	case "admins":
		a.sendAdminList(message)
	case "userinfo":
		a.sendUserInfo(message)
	case "adminlog":
		a.sendAdminAudit(message)
	}
	return true
}

func (a *app) adminDone(message *tgbotapi.Message, action string, target int64) {
	a.adminResult(message, "admin_done", "action", action, "id", strconv.FormatInt(target, 10))
}

func (a *app) adminNoChange(message *tgbotapi.Message, target int64) {
	a.adminResult(message, "admin_no_change", "id", strconv.FormatInt(target, 10))
}

func (a *app) adminStoreError(message *tgbotapi.Message, err error) {
	a.adminResult(message, "admin_db_error", "error", html.EscapeString(err.Error()))
}

func (a *app) sendAdminList(message *tgbotapi.Message) {
	lang := a.langOrDefault(message.From.ID)
	lines := []string{locale.Text("admin_list_title", lang)}
	for _, id := range a.administratorIDs(a.ctx) {
		role := locale.Text("admin_role_admin", lang)
		if a.isOwner(id) {
			role = locale.Text("admin_role_owner", lang)
		}
		lines = append(lines, fmt.Sprintf("<code>%d</code> — %s", id, role))
	}
	if len(lines) == 1 {
		lines = append(lines, locale.Text("admin_empty", lang))
	}
	a.sendText(message.Chat.ID, strings.Join(lines, "\n"), "HTML", nil)
}

func (a *app) sendUserInfo(message *tgbotapi.Message) {
	target, _, ok := parseAdminTarget(message.CommandArguments())
	if !ok {
		a.sendText(message.Chat.ID, adminUsage(a.langOrDefault(message.From.ID), "/userinfo <tg_id>"), "HTML", nil)
		return
	}
	info, known, err := a.store.userInfo(a.ctx, target)
	if err != nil {
		a.adminStoreError(message, err)
		return
	}
	lang := a.langOrDefault(message.From.ID)
	role := locale.Text("admin_role_user", lang)
	if a.isOwner(target) {
		role = locale.Text("admin_role_owner", lang)
	} else if a.isAdmin(target) {
		role = locale.Text("admin_role_admin", lang)
	}
	lines := []string{fmt.Sprintf("<code>%d</code>", target), locale.Text("admin_user_line", lang, "role", role, "known", strconv.FormatBool(known), "lang", firstNonEmpty(info.Language, "—"), "downloads", strconv.FormatInt(info.Downloads, 10))}
	a.sendText(message.Chat.ID, strings.Join(lines, "\n"), "HTML", nil)
}

func (a *app) sendAdminAudit(message *tgbotapi.Message) {
	limit, _ := strconv.Atoi(strings.TrimSpace(message.CommandArguments()))
	records, err := a.store.auditLog(a.ctx, limit)
	if err != nil {
		a.adminStoreError(message, err)
		return
	}
	lines := []string{locale.Text("admin_audit_title", a.langOrDefault(message.From.ID))}
	for _, record := range records {
		lines = append(lines, fmt.Sprintf("%s · <code>%d</code> · %s · <code>%d</code>", record.CreatedAt.Format("01-02 15:04"), record.ActorID, html.EscapeString(record.Action), record.TargetID))
	}
	if len(records) == 0 {
		lines = append(lines, locale.Text("admin_empty", a.langOrDefault(message.From.ID)))
	}
	a.sendText(message.Chat.ID, strings.Join(lines, "\n"), "HTML", nil)
}

func adminTraceStamp(started time.Time) string {
	return time.Since(started).Truncate(time.Millisecond).String()
}

func (a *app) handleAdminPerf(message *tgbotapi.Message) {
	if !a.requireAdmin(message, false) || a.store == nil {
		return
	}
	window := 24 * time.Hour
	label := "24h"
	switch strings.TrimSpace(message.CommandArguments()) {
	case "", "24h":
	case "1h":
		window, label = time.Hour, "1h"
	case "7d":
		window, label = 7*24*time.Hour, "7d"
	case "last":
		a.showLastPerf(message)
		return
	default:
		a.sendText(message.Chat.ID, adminUsage(a.langOrDefault(message.From.ID), "/perf [last|1h|24h|7d]"), "HTML", nil)
		return
	}
	rows, err := a.store.mediaPerformance(a.ctx, time.Now().Add(-window))
	if err != nil {
		a.adminStoreError(message, err)
		return
	}
	lang := a.langOrDefault(message.From.ID)
	lines := []string{locale.Text("admin_perf_title", lang, "window", label)}
	stats, err := a.store.stats(a.ctx)
	if err != nil {
		a.adminStoreError(message, err)
		return
	}
	remoteOK, remoteTotal := 0, 0
	for _, row := range rows {
		if row.Stage == "telegram_upload" && row.Mode == "remote_url" {
			remoteOK += row.OK
			remoteTotal += row.Count
		}
	}
	lines = append(lines, locale.Text("admin_perf_summary", lang,
		"hits", strconv.FormatInt(stats.CachedDeliveries, 10), "total", strconv.FormatInt(stats.DeliveredTracks, 10),
		"ratio", fmt.Sprintf("%.0f", stats.cacheHitRatio()*100),
		"remote_ok", strconv.Itoa(remoteOK), "remote_total", strconv.Itoa(remoteTotal)))
	for index, row := range rows {
		if index >= 12 {
			lines = append(lines, locale.Text("admin_more_stages", lang, "count", strconv.Itoa(len(rows)-index)))
			break
		}
		success := 0
		if row.Count > 0 {
			success = row.OK * 100 / row.Count
		}
		name := row.Stage + "/" + row.Source
		if row.Mode != "" {
			name += ":" + row.Mode
		}
		if row.Format != "" {
			name += ":" + row.Format + ":" + row.Quality
		}
		line := fmt.Sprintf("<code>%s</code> · n=%d · ok=%d%% · p50=%s · p95=%s", html.EscapeString(name), row.Count, success, shortDuration(row.P50), shortDuration(row.P95))
		if row.FailedP95 > 0 {
			line += " · error p95=" + shortDuration(row.FailedP95)
		}
		if row.Throughput > 0 {
			line += " · " + humanSize(row.Throughput, lang) + "/s"
		}
		lines = append(lines, line)
	}
	if len(rows) == 0 {
		lines = append(lines, locale.Text("admin_empty", lang))
	}
	if recorder := activeMediaRecorder.Load(); recorder != nil && recorder.dropped.Load() > 0 {
		lines = append(lines, locale.Text("admin_dropped_samples", lang, "count", strconv.FormatInt(recorder.dropped.Load(), 10)))
	}
	a.sendText(message.Chat.ID, strings.Join(lines, "\n"), "HTML", nil)
}

func shortDuration(value time.Duration) string {
	if value < time.Second {
		return strconv.FormatInt(value.Milliseconds(), 10) + "ms"
	}
	return value.Truncate(100 * time.Millisecond).String()
}

// The requester's last completed attempt. For repeated selections from one
// keyboard keep its initial results time but never sum separate deliveries.
func (a *app) showLastPerf(message *tgbotapi.Message) {
	lang := a.langOrDefault(message.From.ID)
	a.mu.Lock()
	trace, _ := a.lastTrace.get(message.From.ID)
	a.mu.Unlock()
	if trace.id == "" {
		a.sendText(message.Chat.ID, locale.Text("perf_none", lang), "", nil)
		return
	}
	rows, err := a.store.db.QueryContext(a.ctx, `SELECT stage,elapsed_ms,ok,entry_point,format,quality,coalesce(cache_hit,0),track_count,mode,size_bytes
 FROM media_stage_samples WHERE trace_id=? AND trace_id<>'' ORDER BY id DESC`, trace.id)
	if err != nil {
		a.adminStoreError(message, err)
		return
	}
	defer rows.Close()
	var header string
	var cached, searchCached, historySearch, failed, previous, multi bool
	var sourceBytes, outputBytes int64
	var extractions, transfers, zipCopies int
	elapsed := map[string]time.Duration{}
	for rows.Next() {
		var stage, entry, format, quality, mode string
		var ms, size int64
		var tracks int
		var ok, hit bool
		if err = rows.Scan(&stage, &ms, &ok, &entry, &format, &quality, &hit, &tracks, &mode, &size); err != nil {
			break
		}
		if stage == "request_processing" {
			if header != "" {
				previous = true
				continue
			}
			header = locale.Text("perf_last", lang, "entry", html.EscapeString(entry), "format", html.EscapeString(format), "quality", html.EscapeString(quality))
			failed = !ok
			multi = tracks > 1
		}
		if header == "" || previous && stage != "search_results" {
			continue
		}
		switch stage {
		case "search_lookup":
			historySearch = mode == "history_search"
			searchCached = mode == "search_cache" && trace.searchAttempts == 0
		case "source_extract":
			extractions++
		case "source_transfer":
			transfers++
			if ok && sourceBytes == 0 {
				sourceBytes = size
			}
		case "zip_local_copy":
			if ok {
				zipCopies++
			}
		case "telegram_upload":
			if ok && outputBytes == 0 {
				outputBytes = size
			}
		}
		elapsed[stage] += time.Duration(ms) * time.Millisecond
		cached = cached || hit && ok
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		a.adminStoreError(message, err)
		return
	}
	if header == "" {
		a.sendText(message.Chat.ID, locale.Text("perf_none", lang), "", nil)
		return
	}
	lines := []string{header}
	if failed {
		lines = append(lines, locale.Text("perf_failed", lang))
	}
	if cached && !multi {
		lines = append(lines, locale.Text("perf_cached", lang))
	}
	if !multi && trace.stream != nil && transfers == 1 {
		lines = append(lines, trace.stream.describe(lang, sourceBytes, outputBytes, elapsed)...)
	}
	// Parallel tracks overlap. Their summed CPU and network durations would
	// overstate wall time. One album batch has a single wall clock for
	// preparation; its archive chunks are packed and uploaded in order.
	stages := []string{"search_results", "choice_wait", "selection_to_delivery", "request_first_delivery", "first_delivery_processing", "request_total", "request_processing"}
	if !multi {
		stages = append(stages, "dispatch_queue", "lookup_queue", "voice_recognition", "search_lookup", "download_queue", "source_probe", "source_extract", "source_transfer", "mp3_overlap", "source_postprocess", "telegram_upload", "telegram_file_id_send")
	} else if _, album := elapsed["zip_prepare"]; album {
		stages = append(stages, "zip_prepare", "zip_pack", "telegram_upload")
	} else {
		stages = append(stages, "zip_file_id_send")
	}
	for _, stage := range stages {
		if d, ok := elapsed[stage]; ok {
			label := stage
			if stage == "search_lookup" && searchCached {
				label = "search_cached"
			} else if stage == "search_lookup" && historySearch {
				label = "search_history"
			}
			lines = append(lines, locale.Text("perf_"+label, lang)+" · "+shortDuration(d))
			switch stage {
			case "zip_prepare":
				lines = append(lines, "  · "+locale.Text("perf_zip_copies", lang)+" · "+strconv.Itoa(zipCopies))
			case "search_lookup":
				lines = append(lines, locale.Text("perf_search_attempts", lang)+" · "+strconv.FormatInt(trace.searchAttempts, 10))
				if trace.searchAttempts == 1 && !searchCached {
					lines = append(lines, trace.searchProfile.lines(lang)...)
				}
			case "source_extract":
				if extractions == 1 {
					var profile *youtubeProfile
					if trace.stream != nil && transfers == 1 {
						profile = trace.stream.profile
					}
					lines = append(lines, perfSubstages(lang, stage, elapsed, profile)...)
				}
			case "source_transfer", "source_postprocess":
				if transfers == 1 {
					lines = append(lines, perfSubstages(lang, stage, elapsed, nil)...)
				}
			}
		}
	}
	if multi && trace.albumDeno != nil {
		lines = append(lines, "Deno · "+trace.albumDeno.describe(lang))
	}
	a.sendText(message.Chat.ID, strings.Join(lines, "\n"), "HTML", nil)
}

func (s streamProperties) describe(lang string, input, output int64, elapsed map[string]time.Duration) []string {
	var parts []string
	if s.seconds > 0 {
		parts = append(parts, secondsToHMS(s.seconds))
	}
	if s.codec != "" {
		parts = append(parts, s.codec)
	}
	if input > 0 {
		parts = append(parts, humanSize(input, lang))
	}
	var lines []string
	if len(parts) != 0 {
		lines = append(lines, locale.Text("perf_input", lang)+" · "+strings.Join(parts, " · "))
	}
	if output > 0 {
		lines = append(lines, locale.Text("perf_output", lang)+" · "+humanSize(output, lang))
	}
	if s.split {
		lines = append(lines, locale.Text("perf_mp3_split", lang))
	}
	if d := elapsed["mp3_encode"]; d > 0 && s.seconds > 0 {
		lines = append(lines, fmt.Sprintf("%s · %.1f×", locale.Text("perf_mp3_encode", lang), float64(s.seconds)/d.Seconds()))
	}
	return lines
}

func perfSubstages(lang, stage string, elapsed map[string]time.Duration, profile *youtubeProfile) []string {
	names := []string{"transfer_setup", "cover_convert", "transfer_availability", "transfer_first_block", "transfer_headers", "transfer_body", "transfer_remaining", "cover_async"}
	switch stage {
	case "source_extract":
		names = []string{"extract_startup", "extract_metadata", "extract_to_metadata", "extract_selection", "extract_assets"}
	case "source_postprocess":
		names = []string{"mp3_finish", "audio_extract", "tags_cover", "audio_tags", "cover_embed"}
	}
	var lines []string
	for _, name := range names {
		d, ok := elapsed[name]
		if !ok || (d == 0 && (name == "cover_convert" || name == "audio_extract" || name == "mp3_finish")) {
			continue
		}
		// ExtractAudio only checks the format if the stream processor already
		// produced a verified MP3. Do not imply the file was encoded twice.
		if _, streamed := elapsed["mp3_encode"]; name == "audio_extract" && streamed {
			name = "audio_check"
		}
		prefix := "  · "
		if name == "cover_convert" || name == "transfer_availability" || name == "transfer_headers" || name == "transfer_body" {
			prefix = "    ↳ "
		}
		lines = append(lines, prefix+locale.Text("perf_"+name, lang)+" · "+shortDuration(d))
		if name == "extract_metadata" {
			lines = append(lines, profile.lines(lang)...)
		}
	}
	return lines
}
