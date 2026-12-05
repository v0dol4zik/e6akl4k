package main

import (
	"context"
	"testing"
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
