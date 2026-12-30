package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"musicbot/src/internal/extractors"
)

func recognitionTestBin(t *testing.T, name, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestShazamRecognizerHandlesProviderResults(t *testing.T) {
	cases := []struct {
		name   string
		output string
		want   recognizedTrack
		err    error
	}{
		{"recognized", `{"status":"ok","title":" Track ","artist":" Artist "}`, recognizedTrack{Title: "Track", Artist: "Artist"}, nil},
		{"unicode", `{"status":"ok","title":"Песня","artist":"Исполнитель"}`, recognizedTrack{Title: "Песня", Artist: "Исполнитель"}, nil},
		{"no match", `{"status":"not_found"}`, recognizedTrack{}, errMusicNotRecognized},
		{"missing dependency", `{"status":"unavailable"}`, recognizedTrack{}, errRecognitionUnavailable},
		{"timeout", `{"status":"timeout"}`, recognizedTrack{}, context.DeadlineExceeded},
		{"service failure", `{"status":"error"}`, recognizedTrack{}, errRecognitionFailed},
		{"empty title", `{"status":"ok","title":" "}`, recognizedTrack{}, errRecognitionFailed},
		{"malformed metadata", `{"status":"ok","title":42}`, recognizedTrack{}, errRecognitionFailed},
		{"invalid JSON", "invalid output", recognizedTrack{}, errRecognitionFailed},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			ffmpeg := recognitionTestBin(t, "ffmpeg", "for arg in \"$@\"; do output=\"$arg\"; done\nprintf wav > \"$output\"\n")
			python := recognitionTestBin(t, "python", "printf '%s' '"+strings.ReplaceAll(tt.output, "'", "'\"'\"'")+"'\n")
			r := &shazamRecognizer{python: python, ffmpeg: ffmpeg}
			path := filepath.Join(t.TempDir(), "voice")
			got, err := r.recognize(context.Background(), path)
			if got.Title != tt.want.Title || got.Artist != tt.want.Artist || !errors.Is(err, tt.err) {
				t.Fatalf("recognize()=%#v err=%v, want=%#v err=%v", got, err, tt.want, tt.err)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(path), "sample.wav")); !os.IsNotExist(err) {
				t.Fatalf("recognition left its normalized sample: %v", err)
			}
		})
	}
}

func TestShazamRecognizerMissingToolsAndInvalidAudio(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-tool")
	ffmpeg := recognitionTestBin(t, "ffmpeg", "for arg in \"$@\"; do output=\"$arg\"; done\nprintf wav > \"$output\"\n")
	invalid := recognitionTestBin(t, "invalid-ffmpeg", "exit 1\n")
	for _, tt := range []struct {
		name, ffmpeg, python string
		want                 error
	}{
		{"missing ffmpeg", missing, missing, errRecognitionUnavailable},
		{"invalid recording", invalid, missing, errInvalidVoiceAudio},
		{"missing Python", ffmpeg, missing, errRecognitionUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &shazamRecognizer{python: tt.python, ffmpeg: tt.ffmpeg}
			_, err := r.recognize(context.Background(), filepath.Join(t.TempDir(), "voice"))
			if !errors.Is(err, tt.want) {
				t.Fatalf("recognition error=%v want=%v", err, tt.want)
			}
		})
	}
}

func TestRecognitionCommandCancelsChildProcesses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := runRecognitionCommand(ctx, "sh", "-c", "sleep 30 & wait")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 2*time.Second {
		t.Fatalf("recognition helper did not stop its subprocesses: err=%v elapsed=%s", err, time.Since(started))
	}
}

func TestShazamPythonHelperReturnsOnlyMetadata(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python is not installed")
	}
	// Stub the provider at its Python boundary; no network or real Shazam library is needed.
	stub := `import asyncio, json, sys, types
sys.version_info = (3, 11, 0)
fixture = json.loads(sys.argv[2])
class Retry:
    def __init__(self, **kwargs):
        assert kwargs["attempts"] == 2
class RateLimited(Exception):
    pass
class HTTPClient:
    def __init__(self, retry_options):
        assert isinstance(retry_options, Retry)
        self.closed = False
    async def request(self, method, url, **kwargs):
        assert kwargs["raise_for_status"] is True
    async def close(self):
        self.closed = True
class Shazam:
    def __init__(self, http_client):
        assert isinstance(http_client, HTTPClient)
        self.http_client = http_client
        self.closed = False
        import builtins
        builtins.last_shazam = self
    async def recognize(self, path, max_skew=None):
        assert path == "sample.wav"
        assert max_skew == 1e-3
        await self.http_client.request("POST", "https://shazam.test")
        if isinstance(fixture, dict) and "fixture_error" in fixture:
            error = fixture["fixture_error"]
            if error == "import":
                raise ImportError("missing library")
            if error == "timeout":
                raise TimeoutError("provider timeout")
            if error == "rate":
                raise RateLimited("429")
            raise RuntimeError("https://provider.test/?token=secret recording.wav")
        return fixture
    async def close(self):
        self.closed = True
sys.modules["shazamio"] = types.SimpleNamespace(Shazam=Shazam, HTTPClient=HTTPClient)
sys.modules["aiohttp_retry"] = types.SimpleNamespace(ExponentialRetry=Retry)
script = sys.argv[1]
sys.argv = ["recognizer", "sample.wav"]
exec(script, {"__name__": "__main__"})
import builtins
assert builtins.last_shazam.closed
`
	for _, tt := range []struct {
		name, fixture, status string
	}{
		{"track", `{"track":{"title":"Песня","subtitle":"Исполнитель","url":"https://provider.test/?token=secret"}}`, "ok"},
		{"silence", `{"matches":[]}`, "not_found"},
		{"bad result", `[]`, "error"},
		{"bad title", `{"track":{"title":42}}`, "error"},
		{"provider failure", `{"fixture_error":"error"}`, "error"},
		{"missing dependency", `{"fixture_error":"import"}`, "unavailable"},
		{"deadline", `{"fixture_error":"timeout"}`, "timeout"},
		{"rate limited", `{"fixture_error":"rate"}`, "transient"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			output, err := runRecognitionCommand(ctx, python, "-c", stub, extractors.Shazam, tt.fixture)
			if err != nil {
				t.Fatal(err)
			}
			var result map[string]string
			if err := json.Unmarshal(output, &result); err != nil || result["status"] != tt.status {
				t.Fatalf("helper result=%s err=%v", output, err)
			}
			if strings.Contains(string(output), "secret") || strings.Contains(string(output), "recording.wav") {
				t.Fatalf("helper exposed raw provider data: %s", output)
			}
			if tt.status == "ok" && (result["title"] != "Песня" || result["artist"] != "Исполнитель") {
				t.Fatalf("helper lost recognition metadata: %s", output)
			}
		})
	}
}

func TestShazamHelperRejectsUnsupportedPythonBeforeImport(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stub := "import asyncio, sys; sys.version_info = (3, 16, 0); exec(sys.argv[1], {'__name__': '__main__'})"
	output, err := runRecognitionCommand(ctx, python, "-c", stub, extractors.Shazam)
	if err != nil || strings.TrimSpace(string(output)) != `{"status": "unavailable"}` {
		t.Fatalf("unsupported Python did not produce an unavailable result: %s err=%v", output, err)
	}
}

func TestShazamRecognizerDecodesAndBoundsOggVoice(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "voice.oga")
	_, err = runRecognitionCommand(ctx, ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=61", "-c:a", "libopus", "-f", "ogg", path)
	if err != nil {
		t.Fatalf("prepare local Opus sample: %v", err)
	}
	// Verify the actual decoded WAV at the Python boundary without contacting Shazam.
	bin := filepath.Join(t.TempDir(), "python")
	script := "#!" + python + `
import json, os, sys, wave
path = sys.argv[3]
while True:
    with wave.open(path, "rb") as audio:
        assert audio.getnchannels() == 1
        assert audio.getframerate() == 16000
        assert audio.getsampwidth() == 2
        assert 0 < audio.getnframes() <= 12 * 16000
        with open(os.path.join(os.path.dirname(path), "frames.log"), "a") as log:
            log.write(str(os.getpid()) + "\n")
    print(json.dumps({"status": "ok", "title": "Track", "artist": "Artist"}), flush=True)
    line = sys.stdin.readline()
    if not line:
        break
    path = json.loads(line)
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &shazamRecognizer{python: bin, ffmpeg: ffmpeg}
	got, err := r.recognize(ctx, path)
	if err != nil || got.Title != "Track" || got.Artist != "Artist" || got.Votes != 2 || got.Attempts != 2 {
		t.Fatalf("real voice decoding failed: track=%#v err=%v", got, err)
	}
	frames, err := os.ReadFile(filepath.Join(filepath.Dir(path), "frames.log"))
	pids := strings.Fields(string(frames))
	if err != nil || len(pids) != 2 || pids[0] != pids[1] {
		t.Fatalf("recognition did not stop after two agreeing windows: %q err=%v", frames, err)
	}
}

func TestShazamSessionReusesClientUntilNormalizedRetry(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python is not installed")
	}
	dir := t.TempDir()
	stub := `import sys, types, os
sys.modules['aiohttp_retry'] = types.SimpleNamespace(ExponentialRetry=lambda **kwargs: None)
def log(event):
    with open(os.environ['TEST_LOG'], 'a') as f:
        print(event, file=f)
class HTTPClient:
    def __init__(self, **kw): log('client')
    async def close(self): log('closed')
class Shazam:
    def __init__(self, http_client): log('shazam')
    async def recognize(self, path, max_skew):
        log(os.path.basename(path))
        if 'normalized' in path:
            return {'track': {'title': 'Quiet'}}
        if 'segment-a' in path:
            raise TimeoutError('no response')
        return {}
    async def close(self): log('done')
sys.modules['shazamio'] = sys.modules['__main__']
script = sys.argv[2]
sys.argv = sys.argv[2:]
exec(script, {'__name__': '__main__'})
`
	bin := filepath.Join(t.TempDir(), "python")
	if err := os.WriteFile(bin, []byte("#!"+python+"\n"+stub), 0700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("TEST_LOG", log)
	input := filepath.Join(t.TempDir(), "input.wav")
	samples := make([]int16, 40*recognitionSampleRate)
	for i := range samples {
		samples[i] = 100
		if i >= 35*recognitionSampleRate {
			samples[i] = 500
		}
	}
	if err := writeRecognitionWAV(input, samples); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_WAV", input)
	ffmpeg := recognitionTestBin(t, "ffmpeg", `for arg in "$@"; do output="$arg"; done
cp "$TEST_WAV" "$output"`)
	r := &shazamRecognizer{python: bin, ffmpeg: ffmpeg}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	track, err := r.recognize(ctx, filepath.Join(dir, "voice"))
	if err != nil || track.Title != "Quiet" {
		t.Fatalf("got %+v, %v", track, err)
	}
	want := "client shazam segment-a.wav segment-b.wav segment-c.wav segment-normalized.wav done closed"
	if got := strings.Join(strings.Fields(string(mustReadFile(t, log))), " "); got != want {
		t.Fatalf("calls %s", got)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("residual recordings: %v, %v", files, err)
	}
}
