package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
)

func TestMediaLeaderOwnership(t *testing.T) {
	for _, mode := range []string{"reaped", "wait error", "cancel during collection"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newDiskBudget(func() (int64, error) { return 65536, nil }, 0)
				b.probe = func(int) (bool, error) { return false, nil }
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				dir := t.TempDir()
				work, finish, err := monitorDiskWrite(withDiskBudget(ctx, b), dir, 65536)
				if err != nil {
					t.Fatal(err)
				}
				cmd := mediaCommand(work, "true")
				if cmd.Cancel != nil {
					t.Fatal("controlled command has a second signal owner")
				}
				var signals, waits int
				b.leader.kill = func(int) error { signals++; return nil }
				b.leader.observe = func(pid int, flags int) (bool, error) {
					switch mode {
					case "reaped":
						for {
							_, err := unix.Wait4(pid, nil, 0, nil)
							if err == unix.EINTR {
								continue
							}
							if err != nil {
								panic(err)
							}
							break
						}
						cancel() // A CommandContext watcher could now signal a reused ID.
						exited, err := observeLeader(pid, flags)
						if !errors.Is(err, unix.ECHILD) {
							t.Errorf("expected ECHILD, got %v", err)
						}
						return exited, err
					case "wait error":
						return false, unix.EIO
					}
					return observeLeader(pid, 0)
				}
				b.leader.collect = func(c *exec.Cmd) error {
					waits++
					err := c.Wait()
					cancel()
					return err
				}
				err = runMediaCommand(work, cmd)
				synctest.Wait()
				if mode == "cancel during collection" {
					if signals != 1 || !errors.Is(err, context.Canceled) || len(b.groups) != 0 {
						t.Errorf("normal reap: signals=%d err=%v slots=%d", signals, err, len(b.groups))
					}
				} else if signals != 0 || len(b.groups) != 1 || !errors.Is(err, errGroupUnresolved) {
					t.Errorf("unowned leader: signals=%d err=%v slots=%d", signals, err, len(b.groups))
				}
				if waits != 1 {
					t.Errorf("Wait calls=%d", waits)
				}
				_ = os.RemoveAll(dir)
				_ = finish()
				time.Sleep(time.Second)
				synctest.Wait()
				if len(b.groups) != 0 || len(b.leases) != 0 {
					t.Error("not reclaimed after collection and quiet probe")
				}
			})
		})
	}
}

func TestMediaLeaderCallerOutput(t *testing.T) {
	for _, mode := range []string{"progress", "logged"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newDiskBudget(func() (int64, error) { return 65536, nil }, 0)
				b.probe = func(int) (bool, error) { return false, nil }
				dir := t.TempDir()
				work, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), b), dir, 65536)
				if err != nil {
					t.Fatal(err)
				}
				release := make(chan struct{})
				b.leader.collect = func(cmd *exec.Cmd) error {
					err := cmd.Wait()
					_, _ = io.WriteString(cmd.Stdout, "partial")
					_, _ = io.WriteString(cmd.Stderr, "failure")
					<-release
					_, _ = io.WriteString(cmd.Stdout, "late")
					_, _ = io.WriteString(cmd.Stderr, mediaEventPrefix+"complete\n")
					return err
				}
				d := downloader{bin: "true"}
				var stdout []byte
				var stderr string
				var progress int
				manifest := dir + "/manifest"
				if mode == "progress" {
					stdout, stderr, err = d.runWithProgressOnce(work, nil, manifest, func(n, _ int) { progress = n }, 2)
				} else {
					stdout, stderr, err = d.runOnceLogged(work, nil, true)
				}
				if !errors.Is(err, errGroupUnresolved) || stdout != nil || stderr != "" {
					t.Errorf("partial result: %q %q %v", stdout, stderr, err)
				}
				if err := os.WriteFile(manifest, []byte("1\n"), 0600); err != nil {
					t.Fatal(err)
				}
				close(release)
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				if progress != 0 {
					t.Error("progress continued after return")
				}
				_ = os.RemoveAll(dir)
				_ = finish()
				time.Sleep(time.Second)
				synctest.Wait()
			})
		})
	}
}

func TestMediaLeaderMetadataBound(t *testing.T) {
	b := newDiskBudget(func() (int64, error) { return 65536, nil }, 0)
	b.probe = func(int) (bool, error) { return false, nil }
	work, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), b), t.TempDir(), 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	d := downloader{bin: "head"}
	stdout, _, err := d.runOnceLogged(work, []string{"-c", "8388609", "/dev/zero"}, true)
	if stdout != nil || err == nil {
		t.Fatalf("oversized metadata returned %d bytes, err=%v", len(stdout), err)
	}
}

type stalledMediaOutput struct{ entered, release chan struct{} }

func (s stalledMediaOutput) Write(p []byte) (int, error) {
	close(s.entered)
	<-s.release
	return len(p), nil
}

func TestMediaLeaderStalledOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newDiskBudget(func() (int64, error) { return 65536, nil }, 0)
		b.probe = func(int) (bool, error) { return false, nil }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		dir := t.TempDir()
		work, finish, err := monitorDiskWrite(withDiskBudget(ctx, b), dir, 65536)
		if err != nil {
			t.Fatal(err)
		}
		sink := stalledMediaOutput{make(chan struct{}), make(chan struct{})}
		cmd := mediaCommand(work, "printf", "data")
		cmd.Stdout = sink
		done := make(chan error, 1)
		go func() { done <- runMediaCommand(work, cmd) }()
		<-sink.entered
		cancel()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, errGroupUnresolved) || !errors.Is(err, context.Canceled) || len(b.groups) != 1 {
				t.Errorf("stalled copier: %v slots=%d", err, len(b.groups))
			}
		default:
			t.Error("request waited for stalled output")
		}
		close(sink.release)
		synctest.Wait()
		_ = os.RemoveAll(dir)
		_ = finish()
		time.Sleep(time.Second)
		synctest.Wait()
		if len(b.groups) != 0 {
			t.Error("copier not reclaimed")
		}
	})
}

func TestMediaLeaderInterrupted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newDiskBudget(func() (int64, error) { return 65536, nil }, 0)
		b.probe = func(int) (bool, error) { return false, nil }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		dir := t.TempDir()
		work, finish, err := monitorDiskWrite(withDiskBudget(ctx, b), dir, 65536)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		b.leader.observe = func(int, int) (bool, error) {
			cancel()
			calls++
			if calls > 200 {
				return false, unix.EIO
			} // Stop a busy loop in a broken implementation.
			return false, unix.EINTR
		}
		b.leader.kill = func(int) error { t.Error("signal without confirmed ownership"); return nil }
		err = runMediaCommand(work, mediaCommand(work, "true"))
		synctest.Wait()
		if !errors.Is(err, context.Canceled) || calls > 200 {
			t.Errorf("unbounded interrupted waits: calls=%d err=%v", calls, err)
		}
		_ = os.RemoveAll(dir)
		_ = finish()
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(b.groups) != 0 {
			t.Error("interrupted observation never yielded to collection")
		}
	})
}

func TestMediaLeaderBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const grant = 65536
		b := newDiskBudget(func() (int64, error) { return 3 * grant, nil }, 0)
		b.groups = make(chan struct{}, 2)
		entered, release := make(chan struct{}, 2), make(chan struct{})
		var waits, probes, signals int32
		b.leader.observe = func(pid, flags int) (bool, error) { entered <- struct{}{}; <-release; return observeLeader(pid, 0) }
		b.leader.kill = func(int) error { atomic.AddInt32(&signals, 1); return nil }
		b.leader.collect = func(c *exec.Cmd) error { atomic.AddInt32(&waits, 1); return c.Wait() }
		b.probe = func(int) (bool, error) { atomic.AddInt32(&probes, 1); return false, nil }
		cause := errors.New("request stopped")
		for i := range 5 {
			ctx, cancel := context.WithCancelCause(t.Context())
			dir := t.TempDir()
			work, finish, err := monitorDiskWrite(withDiskBudget(ctx, b), dir, grant)
			if err != nil {
				t.Fatal(err)
			}
			cmd := mediaCommand(work, "true")
			stdout, stderr := &limitedBuffer{limit: 32}, &limitedBuffer{limit: 32}
			events := newDownloadEvents(work, nil)
			out, diag := events.stream(), events.stream()
			cmd.Stdout = io.MultiWriter(stdout, out)
			cmd.Stderr = io.MultiWriter(stderr, diag)
			done := make(chan error, 1)
			go func() { done <- runMediaCommand(work, cmd) }()
			if i < cap(b.groups) {
				<-entered
				time.Sleep(10 * time.Second)
				synctest.Wait()
				if len(done) != 0 {
					t.Fatal("uncanceled command timed out")
				}
				cancel(cause)
				time.Sleep(time.Second)
				synctest.Wait()
				select {
				case err = <-done:
					if !errors.Is(err, cause) {
						t.Errorf("lost cause: %v", err)
					}
				default:
					t.Error("blocked leader still owns request after one second")
					close(release)
					<-done
					_ = finish()
					time.Sleep(time.Second)
					synctest.Wait()
					return
				}
				out.close()
				diag.close()
				events.close(false)
				for _, w := range []io.Writer{cmd.Stdout, cmd.Stderr} {
					_, _ = io.WriteString(w, mediaEventPrefix+"downloading:42\n")
				}
				if stdout.String() != "" || stderr.String() != "" || events.transferred != 0 {
					t.Error("late output reached caller or progress stream")
				}
				if startDiskWrite(work) == nil {
					t.Error("quarantined writer reused")
				}
			} else if err = <-done; !errors.Is(err, errGroupUnresolved) || cmd.Process != nil {
				t.Fatalf("slot limit: %v started=%v", err, cmd.Process != nil)
			}
			cancel(nil)
			_ = os.RemoveAll(dir)
			_ = finish()
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if len(b.groups) != 2 || len(b.leases) != 2 || waits != 0 || probes != 0 || signals != 0 || b.monitoring {
			t.Fatal("lost or polled blocked leaders")
		}
		if _, err := b.reserve(t.Context(), grant+1, false, nil); !errors.Is(err, errDiskFull) {
			t.Fatalf("spent outstanding grant: %v", err)
		}
		synctest.Wait()
		close(release)
		synctest.Wait()
		time.Sleep(time.Minute)
		b.mu.Lock()
		b.sampleLocked(nil)
		b.mu.Unlock()
		synctest.Wait()
		if waits != 2 || len(b.groups) != 0 || len(b.leases) != 0 || probes < 2 {
			t.Fatalf("waits=%d probes=%d slots=%d leases=%d", waits, probes, len(b.groups), len(b.leases))
		}
	})
}
