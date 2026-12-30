package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

func TestYouTubeTransferBudget(t *testing.T) {
	t.Run("client retries share first byte timer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, stop := withYouTubeTransferBudget(t.Context())
			defer stop()
			for range 3 {
				e := newDownloadEvents(ctx, nil)
				e.event(mediaEventPrefix + "transfer")
				e.event(mediaEventPrefix + "downloading:0")
				time.Sleep(19 * time.Second)
				e.close(false)
			}
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			time.Sleep(4 * time.Second)
			if !errors.Is(context.Cause(ctx), errYouTubeStalled) {
				t.Fatal(context.Cause(ctx))
			}
		})
	})
	for _, finish := range []bool{false, true} {
		t.Run(fmt.Sprintf("slow stream finished=%v", finish), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := withYouTubeTransferBudget(t.Context())
				defer stop()
				e := newDownloadEvents(ctx, nil)
				e.event(mediaEventPrefix + "transfer")
				for i := 1; i <= 5; i++ {
					time.Sleep(25 * time.Second)
					e.event(fmt.Sprintf("%sdownloading:%d", mediaEventPrefix, i))
				}
				if ctx.Err() != nil {
					t.Fatal(ctx.Err())
				}
				if finish {
					e.event(mediaEventPrefix + "finished:5")
				}
				time.Sleep(26 * time.Second)
				e.event(mediaEventPrefix + "downloading:5")
				time.Sleep(5 * time.Second)
				if finish && ctx.Err() != nil || !finish && !errors.Is(context.Cause(ctx), errYouTubeStalled) {
					t.Fatalf("unexpected cancellation: %v", context.Cause(ctx))
				}
			})
		})
	}
}

func TestYandexRetryBudgetAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		if waitYandexRetry(ctx, 4) || time.Since(start) != 0 {
			t.Fatal("slept into the next attempt's budget")
		}
		if !waitYandexRetry(ctx, 1) || time.Since(start) != time.Second {
			t.Fatal("valid retry skipped")
		}
		time.AfterFunc(time.Millisecond, cancel)
		if waitYandexRetry(ctx, 1) || time.Since(start) != time.Second+time.Millisecond {
			t.Fatal("cancellation didn't interrupt backoff")
		}
	})
}
