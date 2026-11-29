package main

import (
	"context"
	"strings"
)

// yandexTransientNetworkFailure recognises the relay-side TLS and connection
// errors that occur intermittently, especially during Yandex's POST /tracks
// metadata request. yt-dlp already retries inside the extractor, but a full
// process restart obtains a fresh SOCKS connection.
func yandexTransientNetworkFailure(args []string, stderr string, ctx context.Context) bool {
	return ctx != nil && ctx.Err() == nil && yandexMusicArgsTarget(args) && yandexTransientMessage(stderr)
}

func yandexTransientMessage(stderr string) bool {
	low := strings.ToLower(stderr)
	return strings.Contains(low, "timed out") ||
		strings.Contains(low, "connection reset") ||
		strings.Contains(low, "connection has been closed") ||
		strings.Contains(low, "tls/ssl connection has been closed") ||
		strings.Contains(low, "connection has been closed") ||
		strings.Contains(low, "ssl connection has been closed") ||
		strings.Contains(low, "temporarily unavailable") ||
		strings.Contains(low, "temporary network failure") ||
		strings.Contains(low, "connection timed out")
}
