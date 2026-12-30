package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"musicbot/src/internal/extractors"
)

var (
	errMusicNotRecognized     = errors.New("music was not recognized")
	errRecognitionUnavailable = errors.New("music recognition dependencies are unavailable")
	errRecognitionTransient   = errors.New("music recognition service is temporarily unavailable")
	errRecognitionFailed      = errors.New("music recognition service failed")
	errInvalidVoiceAudio      = errors.New("voice audio cannot be decoded")
)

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
	// Keep the helper private to this recording. Go asks for another window
	// only when voting (or the quiet-audio fallback) actually needs one.
	session, err := r.openSession(ctx, segments[0].path)
	if err != nil {
		return recognizedTrack{}, err
	}
	defer session.close()
	results := make([]recognizedTrack, 0, len(segments))
	var recognitionErr error
	attempt := func(segment recognitionSegment) {
		track, err := session.recognizeSegment(segment.path)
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

type shazamSession struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	output io.ReadCloser
	reader *bufio.Reader
	first  bool
}

func (r *shazamRecognizer) openSession(ctx context.Context, first string) (*shazamSession, error) {
	cmd := recognitionCommand(ctx, r.python, "-c", extractors.Shazam, first, "12", "--windows")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, errRecognitionFailed
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, errRecognitionFailed
	}
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return nil, errRecognitionUnavailable
		}
		return nil, errRecognitionFailed
	}
	return &shazamSession{cmd: cmd, input: in, output: out, reader: bufio.NewReaderSize(out, 16*1024), first: true}, nil
}

func (s *shazamSession) close() {
	// EOF lets the adapter close its HTTP client. CommandContext also stops
	// the entire process group if the provider hangs during shutdown.
	s.input.Close()
	s.output.Close()
	_ = s.cmd.Wait()
}

func (s *shazamSession) recognizeSegment(path string) (recognizedTrack, error) {
	if !s.first {
		if err := json.NewEncoder(s.input).Encode(path); err != nil {
			return recognizedTrack{}, errRecognitionFailed
		}
	}
	s.first = false
	output, err := s.reader.ReadSlice('\n')
	if err != nil && err != io.EOF {
		_ = s.cmd.Cancel()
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
func recognitionCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
	return cmd
}

func runRecognitionCommand(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := recognitionCommand(ctx, bin, args...)
	stdout := &limitedBuffer{limit: 16 * 1024}
	stderr := &limitedBuffer{limit: 4 * 1024}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return stdout.buf.Bytes(), err
}
