package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestErrorReportFingerprintFoldsTrackIDs(t *testing.T) {
	tests := []struct {
		a, b string
		same bool
	}{
		{"ERROR: [youtube] dQw4w9WgXcQ: Video unavailable", "ERROR: [youtube] abcdefghijk: Video unavailable", true},
		{"ERROR: [youtube] dQw4w9WgXcQ: Video unavailable", "ERROR: [youtube] dQw4w9WgXcQ: Private video", false},
		{"HTTP Error 403: Forbidden", "http error 403: forbidden", true},
		{"[download] a b: c", "[download] d e: c", false},
	}
	for _, test := range tests {
		got := errorReportFingerprint(test.a) == errorReportFingerprint(test.b)
		if got != test.same {
			t.Errorf("fingerprint(%q)==fingerprint(%q) is %v, want %v", test.a, test.b, got, test.same)
		}
	}
}

func TestErrorReporterFoldsRepeatsInsideWindow(t *testing.T) {
	var now time.Time
	reporter := newErrorReporter(-1001)
	reporter.now = func() time.Time { return now }
	base := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	report := errorReport{Stage: "download", Error: "ERROR: [youtube] a1: Video unavailable"}
	steps := []struct {
		offset  time.Duration
		error   string
		stage   string
		ok      bool
		repeats int
	}{
		{0, report.Error, "download", true, 0},
		{time.Minute, "ERROR: [youtube] b2: Video unavailable", "download", false, 0},
		{2 * time.Minute, report.Error, "download", false, 0},
		{3 * time.Minute, report.Error, "preview", true, 0},
		{errorReportDedupWindow + time.Second, report.Error, "download", true, 2},
		{errorReportDedupWindow + 2*time.Second, report.Error, "download", false, 0},
	}
	for i, step := range steps {
		now = base.Add(step.offset)
		repeats, ok := reporter.admit(errorReport{Stage: step.stage, Error: step.error})
		if ok != step.ok || repeats != step.repeats {
			t.Fatalf("step %d: ok=%v repeats=%d, want ok=%v repeats=%d", i, ok, repeats, step.ok, step.repeats)
		}
	}
}

func TestFormatErrorReportRedactsAndEscapes(t *testing.T) {
	entry := errorReportEntry{
		report: errorReport{
			Stage:  "download",
			UserID: 42,
			URL:    "https://www.youtube.com/watch?v=dQw4w9WgXcQ&token=secret&list=PL1",
			Query:  "<b>daft</b> punk",
			Format: "mp3 320",
			Error:  "failed <script> https://rr1.googlevideo.com/videoplayback?id=1&k=signed-secret",
		},
		repeats: 3,
	}
	text := formatErrorReport(entry, "listener_1", "ru")
	for _, want := range []string{
		"<code>download</code>",
		"<code>42</code> @listener_1",
		"v=dQw4w9WgXcQ",
		"list=PL1",
		"&lt;b&gt;daft&lt;/b&gt; punk",
		"mp3 320",
		"failed &lt;script&gt;",
		"[redacted]",
		"3",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report does not contain %q:\n%s", want, text)
		}
	}
	for _, leaked := range []string{"token=secret", "signed-secret", "<script>"} {
		if strings.Contains(text, leaked) {
			t.Errorf("report leaks %q:\n%s", leaked, text)
		}
	}
	chatOnly := formatErrorReport(errorReportEntry{report: errorReport{Stage: "send", ChatID: -100, Error: "x"}}, "", "en")
	if !strings.Contains(chatOnly, "chat: <code>-100</code>") || strings.Contains(chatOnly, "user:") {
		t.Fatalf("chat-only report=%s", chatOnly)
	}
}

func TestReportErrorPostsToCacheChannel(t *testing.T) {
	dir := t.TempDir()
	state, err := openStore(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	telegram := &cookieTestTelegram{}
	application := newCookieTestApp(t, telegram, state, dir)
	application.cfg.ErrorReportDM = "all"
	reporter := newErrorReporter(-1001)
	reporter.interval = 0
	application.errorReports = reporter
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go application.runErrorReporter(ctx, reporter)

	application.reportError(errorReport{Stage: "download", UserID: 11, URL: "https://youtu.be/abc", Error: "HTTP Error 403: Forbidden"})
	application.reportError(errorReport{Stage: "download", UserID: 11, URL: "https://youtu.be/abc", Error: "HTTP Error 403: Forbidden"})
	application.reportError(errorReport{Stage: "download", UserID: 11, Error: context.Canceled.Error()})
	application.reportError(errorReport{Stage: "search", UserID: 11, Query: "daft punk", Error: "yt-dlp exited"})
	application.reportError(errorReport{Stage: "search", UserID: 11, Error: "  "})

	var calls []struct{ method, chatID, text, markup string }
	deadline := time.Now().Add(2 * time.Second)
	for len(calls) < 4 && time.Now().Before(deadline) {
		calls = append(calls, telegram.snapshot()...)
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	calls = append(calls, telegram.snapshot()...)
	if len(calls) != 4 {
		t.Fatalf("want 4 posts (2 operator, 2 admin DM copies), got %#v", calls)
	}
	if calls[0].chatID != "-1001" || !strings.Contains(calls[0].text, "download") || !strings.Contains(calls[0].text, "403") {
		t.Fatalf("first post=%#v", calls[0])
	}
	if calls[1].chatID != "10" || !strings.Contains(calls[1].text, "403") {
		t.Fatalf("admin DM copy of the first post=%#v", calls[1])
	}
	if calls[2].chatID != "-1001" || !strings.Contains(calls[2].text, "daft punk") {
		t.Fatalf("second post=%#v", calls[2])
	}
	if calls[3].chatID != "10" || !strings.Contains(calls[3].text, "daft punk") {
		t.Fatalf("admin DM copy of the second post=%#v", calls[3])
	}
	counters, err := state.counters(context.Background())
	if err != nil || counters["error_reports_sent"] != 4 {
		t.Fatalf("counters=%v err=%v", counters, err)
	}
}

func TestReportErrorDropsWhenQueueIsFull(t *testing.T) {
	dir := t.TempDir()
	state, err := openStore(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	application := newCookieTestApp(t, &cookieTestTelegram{}, state, dir)
	application.errorReports = newErrorReporter(-1001)
	for i := 0; i <= errorReportQueueSize; i++ {
		application.reportError(errorReport{Stage: "download", Error: fmt.Sprintf("distinct failure %d", i)})
	}
	counters, err := state.counters(context.Background())
	if err != nil || counters["error_reports_dropped"] != 1 {
		t.Fatalf("counters=%v err=%v", counters, err)
	}
}

func TestStartErrorReporterPicksChat(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name         string
		cache, error int64
		want         int64
	}{
		{name: "disabled without chats", want: 0},
		{name: "cache channel by default", cache: -1001, want: -1001},
		{name: "error chat overrides", cache: -1001, error: -1002, want: -1002},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			application := newCookieTestApp(t, &cookieTestTelegram{}, nil, dir)
			application.cfg.CacheChatID, application.cfg.ErrorChatID = test.cache, test.error
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			application.startErrorReporter(ctx)
			got := int64(0)
			if application.errorReports != nil {
				got = application.errorReports.chatID
			}
			if got != test.want {
				t.Fatalf("chat=%d want %d", got, test.want)
			}
		})
	}
}

func TestDeliveryFailuresCapLines(t *testing.T) {
	failures := deliveryFailures{total: 9}
	for i := 1; i <= 7; i++ {
		failures.add(i, "boom")
	}
	if failures.count != 7 || len(failures.lines) != maxDeliveryFailureLines || failures.lines[0] != "[1/9] boom" {
		t.Fatalf("failures=%#v", failures)
	}
}

func TestDiagnosticsShareRedaction(t *testing.T) {
	for _, msg := range []string{"failed https://user:SAMPLE@host.invalid/file?signature=SAMPLE", "proxy socks5://user:SAMPLE@host.invalid", "Cookie: sid=SAMPLE", "Authorization: Bearer SAMPLE", "api_key=SAMPLE", "&k=SAMPLE"} {
		var buf strings.Builder
		w := diagnosticWriter{&buf}
		if n, err := w.Write([]byte(msg)); n != len(msg) || err != nil {
			t.Fatal(n, err)
		}
		trace := newDownloadTrace()
		trace.add("failed %s", msg)
		for _, text := range []string{trace.text(), buf.String(), humanizeError(msg), formatErrorReport(errorReportEntry{report: errorReport{Error: msg, Query: msg}}, "listener", "en")} {
			if strings.Contains(text, "SAMPLE") {
				t.Fatal(text)
			}
		}
	}
}

func TestPersonalReportModes(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		target int64
		want   int
	}{
		{"spikes", -1001, 3}, {"off", -1001, 2}, {"all", -1001, 4}, {"all", 10, 2},
	} {
		telegram := &statusTestTelegram{}
		a, _, _, _ := newStatusTestApp(t, telegram)
		a.cfg.ErrorReportDM = tc.mode
		r := a.errorReports
		for _, user := range []int64{11, 11, 10, 12, 13, 14} {
			a.reportError(errorReport{Stage: "disk", Error: errDiskFull.Error(), UserID: user})
		}
		for len(r.queue) > 0 {
			a.postErrorReport(t.Context(), tc.target, <-r.queue)
		}
		calls := telegram.snapshot()
		if len(calls) != tc.want || calls[0].chatID != fmt.Sprint(tc.target) || !calls[0].silent || calls[len(calls)-1].silent || !strings.Contains(calls[0].markup, "erp:copy:") {
			t.Fatalf("%+v: %#v", tc, calls)
		}
		if tc.mode == "spikes" && (calls[1].chatID != "-1001" || calls[2].chatID != "10") {
			t.Fatal(calls)
		}
	}
}

func TestDiskIncidentTimeline(t *testing.T) {
	r := newErrorReporter(-1001)
	now := time.Date(2026, 12, 23, 21, 33, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	report := errorReport{Stage: "disk", Error: errDiskFull.Error()}
	for i, minutes := range []int{0, 6, 2, 94} {
		now = now.Add(time.Duration(minutes) * time.Minute)
		n, ok := r.admit(report)
		if ok != (i == 0 || i == 3) {
			t.Fatalf("step %d", i)
		}
		if i == 3 {
			for _, lang := range []string{"ru", "en"} {
				text := formatErrorReport(errorReportEntry{report: report, repeats: n}, "", lang)
				if n != 2 || strings.Contains(text, "10") || !strings.Contains(text, "2") {
					t.Fatal(text)
				}
			}
		}
	}
	warned := false
	for _, tc := range []struct {
		free int64
		err  error
		key  string
	}{{901, nil, "admin_disk_warning"}, {0, context.Canceled, ""}, {900, nil, ""}, {1040, nil, ""}, {1200, nil, "admin_disk_recovered"}, {1200, nil, ""}} {
		next, key := diskNotice(warned, tc.free, 1024, tc.err)
		if key != tc.key {
			t.Fatalf("%+v: %s", tc, key)
		}
		warned = next
	}
}

func TestReportSourceFailuresSeparatelyFromSend(t *testing.T) {
	a, _, _, _ := newStatusTestApp(t, &statusTestTelegram{})
	failures := deliveryFailures{total: 10}
	failures.addSource(3, "Видео недоступно (удалено или заблокировано).")
	failures.addSource(10, "HTTP Error 403: Forbidden")
	a.reportDeliveryFailures("send", 11, "mp3", failures)
	if len(a.errorReports.queue) != 1 || (<-a.errorReports.queue).report.Stage != "download" {
		t.Fatal("wrong source stage")
	}
	failures.add(2, "telegram timeout")
	a.reportDeliveryFailures("send", 11, "mp3", failures)
	if len(a.errorReports.queue) != 1 || (<-a.errorReports.queue).report.Stage != "send" {
		t.Fatal("wrong mixed stage")
	}
}

// Anonymized replay including the four folded events. The independent
// filesystem monitor's warning is tested in TestDiskIncidentTimeline.
func TestIncidentReportReplay(t *testing.T) {
	telegram := &statusTestTelegram{}
	a, state, _, _ := newStatusTestApp(t, telegram)
	a.cfg.ErrorReportDM = "spikes"
	r := a.errorReports
	var now time.Time
	r.now = func() time.Time { return now }
	const denied = "ERROR: unable to download video data: HTTP Error 403: Forbidden"
	const route = "[Errno 101] Network is unreachable"
	disk := errDiskFull.Error()
	for _, tc := range []struct {
		day, hour, minute int
		user              int64
		stage, message    string
	}{
		{19, 22, 3, 11, "download", "[Errno -2] Name or service not known"},
		{20, 2, 24, 12, "download", denied},
		{20, 14, 58, 13, "disk", disk},
		{20, 15, 15, 14, "download", "[3/10] Видео недоступно\n[10/10] " + denied},
		{20, 15, 26, 13, "disk", disk},
		{20, 21, 10, 12, "download", denied},
		{22, 18, 49, 15, "download", route}, {22, 18, 51, 15, "download", route},
		{23, 6, 21, 16, "download", "[Errno -3] Temporary failure in name resolution"},
		{23, 8, 59, 17, "download", "The read operation timed out"},
		{23, 21, 33, 18, "disk", disk}, {23, 21, 39, 18, "disk", disk}, {23, 21, 41, 18, "disk", disk},
		{23, 23, 15, 19, "disk", disk}, {23, 23, 15, 19, "disk", disk},
		{25, 2, 52, 13, "preview", "[Errno 104] Connection reset by peer"},
		{25, 9, 29, 13, "preview", "The handshake operation timed out"},
	} {
		now = time.Date(2026, 12, tc.day, tc.hour, tc.minute, 0, 0, time.UTC)
		a.reportError(errorReport{Stage: tc.stage, UserID: tc.user, Error: tc.message})
		for len(r.queue) > 0 {
			a.postErrorReport(t.Context(), -1001, <-r.queue)
		}
	}
	calls := telegram.snapshot()
	real, _, err := state.errorReportCounts(t.Context(), time.Time{})
	if err != nil || real != 17 || len(calls) != 13 {
		t.Fatalf("saved=%d posted=%d err=%v", real, len(calls), err)
	}
	for _, call := range calls {
		if call.chatID != "-1001" || !call.silent || !strings.Contains(call.markup, "erp:copy:") {
			t.Fatalf("unexpected delivery %+v", call)
		}
	}
}
