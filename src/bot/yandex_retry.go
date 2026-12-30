package main

import (
	"context"
	"strings"
	"time"
)

// yandexTransientNetworkFailure recognises relay-side TLS/connection errors
// and Yandex's intermittent signature rejection. yt-dlp already retries inside
// the extractor, but a full process restart obtains a fresh SOCKS connection.
func yandexTransientNetworkFailure(args []string, stderr string, ctx context.Context) bool {
	return ctx != nil && ctx.Err() == nil && yandexMusicArgsTarget(args) && yandexTransientMessage(stderr)
}

func yandexTransientMessage(stderr string) bool {
	low := strings.ToLower(stderr)
	return transientNetworkKind(low) != "" || strings.Contains(low, "temporarily unavailable") || strings.Contains(low, "request signature rejected")
}

const minimumRetryTime = 5 * time.Second

// A backoff must not consume the time needed by the next attempt.
func waitYandexRetry(ctx context.Context, attempt int) bool {
	delay := time.Duration(attempt) * time.Second
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < delay+minimumRetryTime {
		return false
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return retryBudget(ctx)
	}
}

func retryBudget(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() == nil && (!ok || time.Until(deadline) >= minimumRetryTime)
}

// Return only fixed labels, since stderr can contain signed URLs.
func transientNetworkKind(stderr string) string {
	low := strings.ToLower(stderr)
	switch {
	case strings.Contains(low, "network is unreachable"):
		return "unreachable"
	case strings.Contains(low, "name or service not known"), strings.Contains(low, "temporary failure in name resolution"):
		return "dns"
	case strings.Contains(low, "timed out"):
		return "timeout"
	case strings.Contains(low, "connection reset"), strings.Contains(low, "connection has been closed"), strings.Contains(low, "temporary network failure"):
		return "reset"
	}
	return ""
}
