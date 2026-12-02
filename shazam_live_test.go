package main

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Opt-in real Shazam verification with a user-provided music clip. The helper
// prints only returned metadata and vote counts, never audio or provider URLs.
func TestShazamLive(t *testing.T) {
	path := os.Getenv("SHAZAM_LIVE_AUDIO")
	if path == "" {
		t.Skip("set SHAZAM_LIVE_AUDIO for live Shazam verification")
	}
	python := os.Getenv("SHAZAM_PYTHON")
	if python == "" {
		python = "python3"
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	recognizer := &shazamRecognizer{python: python, ffmpeg: ffmpeg}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	track, err := recognizer.recognize(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if track.Title == "" || track.Votes == 0 || track.Attempts == 0 {
		t.Fatalf("invalid live recognition result: %#v", track)
	}
	t.Logf("recognized %q by %q: votes=%d attempts=%d alternatives=%d", track.Title, track.Artist, track.Votes, track.Attempts, len(track.Alternatives))
}
