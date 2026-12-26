package main

import (
	"context"
	"testing"
	"time"
)

func TestYandexTransientNetworkFailure(t *testing.T) {
	args := []string{"--", "https://music.yandex.ru/album/20262345"}
	messages := []string{
		"_ssl.c:975: The handshake operation timed out",
		"connection timed out",
		"connection reset by peer",
		"temporary network failure",
		"TLS/SSL connection has been closed (EOF)",
		"Yandex Music: request signature rejected (403 not-allowed)",
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, message := range messages {
		if yandexTransientNetworkFailure(args, message, cancelled) {
			t.Fatalf("message %q should not be retried after cancellation", message)
		}
	}
	for _, message := range messages {
		if !yandexTransientNetworkFailure(args, message, context.Background()) {
			t.Fatalf("message %q should be retryable", message)
		}
	}
	if yandexTransientNetworkFailure([]string{"--", "https://youtu.be/x"}, "timed out", context.Background()) {
		t.Fatal("non-Yandex source must not be retried")
	}
}

func TestTransientRetryBoundaries(t *testing.T) {
	for message, want := range map[string]string{
		"[Errno -2] Name or service not known":            "dns",
		"[Errno -3] Temporary failure in name resolution": "dns",
		"[Errno 101] Network is unreachable":              "unreachable",
		"[Errno 104] Connection reset by peer":            "reset",
		"_ssl.c:975: The handshake operation timed out":   "timeout",
		"HTTP Error 403: Forbidden":                       "",
		"HTTP Error 429: Too many requests":               "",
	} {
		if got := transientNetworkKind(message); got != want {
			t.Errorf("%q => %q", message, got)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	short, done := context.WithTimeout(t.Context(), time.Second)
	defer done()
	if retryBudget(ctx) || retryBudget(short) || !retryBudget(context.Background()) {
		t.Fatal("incorrect deadline handling")
	}
	if youtubeMediaForbidden("ERROR: [youtube] HTTP Error 403: Forbidden") || youtubeMediaForbidden("unable to download video data: reset\nAPI: HTTP Error 403: Forbidden") {
		t.Fatal("unrelated 403 must not trigger authenticated fallback")
	}
}
