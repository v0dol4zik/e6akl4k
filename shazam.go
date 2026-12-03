package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	errMusicNotRecognized     = errors.New("music was not recognized")
	errRecognitionUnavailable = errors.New("music recognition dependencies are unavailable")
	errRecognitionTransient   = errors.New("music recognition service is temporarily unavailable")
	errRecognitionFailed      = errors.New("music recognition service failed")
	errInvalidVoiceAudio      = errors.New("voice audio cannot be decoded")
)

//go:embed shazam_recognize.py
var shazamScript string

type recognizedTrack struct {
	Title  string `json:"title"`
	Artist string `json:"artist"`
	// Votes and Attempts describe agreement between recognition windows. Alternatives
	// are other distinct Shazam results, ordered by votes; neither is provider metadata.
	Votes        int               `json:"-"`
	Attempts     int               `json:"-"`
	Uncertain    bool              `json:"-"`
	Alternatives []recognizedTrack `json:"-"`
}

type musicRecognizer interface {
	recognize(context.Context, string) (recognizedTrack, error)
}

type shazamRecognizer struct {
	python string
	ffmpeg string
}

func (r *shazamRecognizer) recognize(ctx context.Context, path string) (recognizedTrack, error) {
	ctx, cancel := context.WithTimeout(ctx, 65*time.Second)
	defer cancel()
	// Normalize only a bounded sample locally. Shazam receives its fingerprint, not a media URL.
	wav := filepath.Join(filepath.Dir(path), "sample.wav")
	defer os.Remove(wav)
	_, err := runRecognitionCommand(ctx, r.ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "file,pipe", "-i", path, "-map", "0:a:0", "-t", "60",
		"-threads", "1", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", "-f", "wav", wav)
	if err != nil {
		if ctx.Err() != nil {
			return recognizedTrack{}, ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return recognizedTrack{}, errRecognitionUnavailable
		}
		return recognizedTrack{}, errInvalidVoiceAudio
	}
	segments, cleanup, err := prepareRecognitionSegments(wav)
	if err != nil {
		return recognizedTrack{}, err
	}
	defer cleanup()
	results := make([]recognizedTrack, 0, len(segments))
	var recognitionErr error
	attempt := func(segment recognitionSegment) {
		track, err := r.recognizeSegment(ctx, segment.path)
		if err == nil {
			results = append(results, track)
			return
		}
		if !errors.Is(err, errMusicNotRecognized) && recognitionErr == nil {
			recognitionErr = err
		}
	}
	for _, segment := range segments {
		if ctx.Err() != nil {
			break
		}
		attempt(segment)
		if len(results) >= 2 {
			best := summarizeRecognitionResults(results)
			if best.Votes >= 2 && !best.Uncertain {
				break
			}
		}
	}
	// A normalized retry is deliberately made only after every raw window missed.
	if len(results) == 0 && ctx.Err() == nil && len(segments) > 0 {
		if normalized, ok := normalizeRecognitionSamples(segments[0].samples); ok {
			normalizedPath := filepath.Join(filepath.Dir(wav), "segment-normalized.wav")
			if err := writeRecognitionWAV(normalizedPath, normalized); err == nil {
				defer os.Remove(normalizedPath)
				attempt(recognitionSegment{path: normalizedPath, samples: normalized})
			}
		}
	}
	if len(results) > 0 {
		return summarizeRecognitionResults(results), nil
	}
	if ctx.Err() != nil {
		return recognizedTrack{}, ctx.Err()
	}
	if recognitionErr != nil {
		return recognizedTrack{}, recognitionErr
	}
	return recognizedTrack{}, errMusicNotRecognized
}

func (r *shazamRecognizer) recognizeSegment(ctx context.Context, path string) (recognizedTrack, error) {
	output, err := runRecognitionCommand(ctx, r.python, "-c", shazamScript, path, strconv.Itoa(12))
	if err != nil {
		if ctx.Err() != nil {
			return recognizedTrack{}, ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return recognizedTrack{}, errRecognitionUnavailable
		}
		return recognizedTrack{}, errRecognitionFailed
	}
	var result struct {
		Status string `json:"status"`
		recognizedTrack
	}
	if err := json.Unmarshal(output, &result); err != nil {
		return recognizedTrack{}, errRecognitionFailed
	}
	switch result.Status {
	case "not_found":
		return recognizedTrack{}, errMusicNotRecognized
	case "unavailable":
		return recognizedTrack{}, errRecognitionUnavailable
	case "transient":
		return recognizedTrack{}, errRecognitionTransient
	case "invalid_audio":
		return recognizedTrack{}, errInvalidVoiceAudio
	case "timeout":
		return recognizedTrack{}, context.DeadlineExceeded
	case "ok":
		result.Title = shortenRunes(strings.TrimSpace(result.Title), maxTitleLength)
		result.Artist = shortenRunes(strings.TrimSpace(result.Artist), maxTitleLength)
		if result.Title != "" {
			return result.recognizedTrack, nil
		}
	}
	return recognizedTrack{}, errRecognitionFailed
}

// Killing the process group also stops ffmpeg or any other helper started by Python.
func runRecognitionCommand(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
	stdout := &limitedBuffer{limit: 16 * 1024}
	stderr := &limitedBuffer{limit: 4 * 1024}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return stdout.buf.Bytes(), err
}
