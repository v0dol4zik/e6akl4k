package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestFinalReviewDiskStopClosesWriterProcessGroup(t *testing.T) {
	for _, runner := range []string{"yt_dlp_progress", "yt_dlp_logged", "vk_encode", "vk_cover", "cover_convert"} {
		t.Run(runner, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			root, state := t.TempDir(), t.TempDir()
			gate, pidFile, ready := filepath.Join(state, "gate"), filepath.Join(state, "child-pid"), filepath.Join(state, "ready")
			if err := syscall.Mkfifo(gate, 0600); err != nil {
				t.Fatal(err)
			}
			unblock, err := os.OpenFile(gate, os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer unblock.Close()
			// The child stays in the leader's process group. Give it its own file
			// descriptor so it can still write after the leader and its pipes exit.
			path := filepath.Join(root, "writer.part")
			script := fmt.Sprintf(`#!/bin/sh
set -eu
(
  exec 3<%q
  exec 4>>%q
  printf before >&4
  : >%q
  IFS= read -r message <&3
  printf after >&4
) </dev/null >/dev/null 2>&1 &
printf '%%s\n' "$!" >%q
wait
`, gate, path, ready, pidFile)
			bin := filepath.Join(state, "writer")
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			d := &downloader{bin: bin, ffmpegBin: bin}
			var available atomic.Int64
			available.Store(reviewDiskFloor + 1<<20)
			budget := newDiskBudget(func() (int64, error) { return available.Load(), nil }, reviewDiskFloor)
			work, finish, err := monitorDiskWrite(withDiskBudget(ctx, budget), root, 64<<10)
			if err != nil {
				t.Fatal(err)
			}
			defer finish()
			result := make(chan error, 1)
			go func() {
				switch runner {
				case "yt_dlp_progress":
					_, _, err := d.runWithProgressOnce(work, nil, filepath.Join(root, "manifest"), nil, 1)
					result <- err
				case "yt_dlp_logged":
					_, _, err := d.runOnceLogged(work, nil, false)
					result <- err
				case "vk_encode":
					_, err := d.encodeVKMP3(work, filepath.Join(root, "input.mp3"), "320")
					result <- err
				case "vk_cover":
					cover := make(chan []byte, 1)
					cover <- []byte("fixture")
					d.attachReadyVKCover(work, filepath.Join(root, "input.mp3"), cover)
					result <- context.Cause(work)
				case "cover_convert":
					result <- d.convertImage(work, filepath.Join(root, "input.png"), filepath.Join(root, "output.png"), "")
				}
			}()
			var pid int
			waitReviewStage(t, ctx, "child has written and is waiting", func() bool {
				raw, _ := os.ReadFile(pidFile)
				pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
				_, err := os.Stat(ready)
				return pid > 0 && err == nil
			})
			available.Store(reviewDiskFloor - 1)
			if err := checkDiskWrite(work); !errors.Is(err, errDiskFull) {
				t.Fatalf("no disk stop: %v", err)
			}
			select {
			case err := <-result:
				if !errors.Is(err, errDiskFull) {
					t.Fatalf("writer returned %v", err)
				}
			case <-ctx.Done():
				t.Fatal("the command didn't return after disk stop")
			}
			if _, err := unblock.WriteString("continue\n"); err != nil {
				t.Fatal(err)
			}
			waitReviewStage(t, ctx, "child exited or was reaped", func() bool {
				process, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
				if err != nil {
					return os.IsNotExist(err)
				}
				_, state, _ := strings.Cut(string(process), ") ")
				return strings.HasPrefix(state, "Z ") || strings.HasPrefix(state, "X ")
			})
			if raw, err := os.ReadFile(path); string(raw) != "before" || err != nil {
				t.Fatalf("child was able to write after errDiskFull: file=%q err=%v", raw, err)
			}
		})
	}
}

func TestDiskProcessNormalExitAndUserCancellation(t *testing.T) {
	for _, userCancel := range []bool{false, true} {
		t.Run(fmt.Sprint(userCancel), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			// An unrelated process group stays live until explicitly released.
			other := exec.CommandContext(ctx, "sh", "-c", `read -r word; printf '%s' "$word"`)
			other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			var otherOutput bytes.Buffer
			other.Stdout = &otherOutput
			input, err := other.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := other.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = input.Close()
				_ = other.Wait()
			}()

			root := t.TempDir()
			gate, output := filepath.Join(root, "gate"), filepath.Join(root, "out.png")
			if err := syscall.Mkfifo(gate, 0600); err != nil {
				t.Fatal(err)
			}
			fifo, err := os.OpenFile(gate, os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer fifo.Close()
			bin, pidFile := filepath.Join(root, "ffmpeg"), filepath.Join(root, "pid")
			script := fmt.Sprintf("#!/bin/sh\n(printf before >%q; read -r line <%q; printf after >>%q) >/dev/null 2>&1 &\nprintf '%%s\\n' \"$!\" >%q\nwait\n", output, gate, output, pidFile)
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			d := &downloader{ffmpegBin: bin}
			request, stop := context.WithCancel(ctx)
			defer stop()
			budget := newDiskBudget(func() (int64, error) { return reviewDiskFloor + 1<<20, nil }, reviewDiskFloor)
			work, finish, err := monitorDiskWrite(withDiskBudget(request, budget), root, 64<<10)
			if err != nil {
				t.Fatal(err)
			}
			defer finish()
			done := make(chan error, 1)
			go func() { done <- d.convertImage(work, "in.png", output, "") }()
			var childPID string
			waitReviewStage(t, ctx, "the group to start writing", func() bool {
				raw, _ := os.ReadFile(pidFile)
				childPID = strings.TrimSpace(string(raw))
				return childPID != "" && regularFileSize(output) == 6
			})
			if userCancel {
				stop()
			} else if _, err := fifo.WriteString("continue\n"); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if userCancel && !errors.Is(err, context.Canceled) || !userCancel && err != nil {
					t.Fatalf("user cancel=%v: %v", userCancel, err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			want := "beforeafter"
			if userCancel {
				want = "before"
				raw, err := os.ReadFile(filepath.Join("/proc", childPID, "stat"))
				_, state, _ := strings.Cut(string(raw), ") ")
				if !os.IsNotExist(err) && !strings.HasPrefix(state, "Z ") && !strings.HasPrefix(state, "X ") {
					t.Fatalf("user cancellation returned while child %s was live: %q, err=%v", childPID, raw, err)
				}
			}
			if raw, err := os.ReadFile(output); err != nil || string(raw) != want {
				t.Fatalf("output=%q, want %q; error=%v", raw, want, err)
			}
			if _, err := input.Write([]byte("unrelated\n")); err != nil {
				t.Fatal(err)
			}
			if err := other.Wait(); err != nil || otherOutput.String() != "unrelated" {
				t.Fatalf("unrelated group did not survive: %q, err=%v", otherOutput.String(), err)
			}
		})
	}
}

func TestDiskOptionalCoverDoesNotRiskReadyAudio(t *testing.T) {
	const unit, floor int64 = 64 << 10, reviewDiskFloor
	root := t.TempDir()
	session := filepath.Join(root, "source")
	if err := os.Mkdir(session, 0700); err != nil {
		t.Fatal(err)
	}
	path, marker := filepath.Join(session, "audio.mp3"), filepath.Join(root, "started")
	budget := newDiskBudget(func() (int64, error) { return floor + 5*unit/2 - regularFileSize(path), nil }, floor)
	work, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), budget), session, 2*unit)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if err := os.WriteFile(path, make([]byte, unit), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkpointDiskWrite(work); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "ffmpeg")
	if err := os.WriteFile(bin, []byte(fmt.Sprintf("#!/bin/sh\n: > %q\n", marker)), 0700); err != nil {
		t.Fatal(err)
	}
	cover := make(chan []byte, 1)
	cover <- []byte("fixture")
	(&downloader{ffmpegBin: bin, downloadDir: root}).attachReadyVKCover(work, path, cover)
	if _, err := os.Stat(marker); !os.IsNotExist(err) || work.Err() != nil || regularFileSize(path) != unit {
		t.Fatalf("optional rewrite ran or lost its ready input: start=%v writer=%v size=%d", err, work.Err(), regularFileSize(path))
	}
}

func waitReviewStage(t *testing.T, ctx context.Context, what string, ready func() bool) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting until %s: %v", what, ctx.Err())
		case <-ticker.C:
		}
	}
}
