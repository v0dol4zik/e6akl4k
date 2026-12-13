package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestMediaGroupShutdown(t *testing.T) {
	for _, tc := range []struct {
		name       string
		live       int
		inspectErr error
		cancel     bool
		want       error
	}{
		{name: "normal"},
		{name: "delayed", live: 3},
		{name: "unknown", inspectErr: os.ErrPermission, want: errGroupUnresolved},
		{name: "live", live: 10000, want: errGroupUnresolved},
		{name: "cancel", live: 10000, cancel: true, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const grant = 64 << 10
				b := newDiskBudget(func() (int64, error) { return grant, nil }, 0)
				// Real process startup must not advance the virtual shutdown clock.
				b.leader.observe = func(pid, _ int) (bool, error) { return observeLeader(pid, 0) }
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				calls := 0
				recovered := false
				rechecking := make(chan struct{})
				release := make(chan struct{})
				b.probe = func(pid int) (bool, error) {
					calls++
					if recovered {
						close(rechecking)
						<-release
						return false, nil
					}
					if tc.cancel {
						stop()
					}
					return calls <= tc.live, tc.inspectErr
				}
				dir := t.TempDir()
				work, finish, err := monitorDiskWrite(withDiskBudget(ctx, b), dir, grant)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "audio"), make([]byte, grant), 0600); err != nil {
					t.Fatal(err)
				}
				if err := checkpointDiskWrite(work); err != nil {
					t.Fatal(err)
				}
				cmd := mediaCommand(work, "true")
				start := time.Now()
				err = runMediaCommand(work, cmd)
				if !errors.Is(err, tc.want) || cmd.ProcessState == nil || time.Since(start) > groupShutdownTimeout {
					t.Fatalf("shutdown: %v, state %v, elapsed %v", err, cmd.ProcessState, time.Since(start))
				}
				if tc.want == nil {
					if calls != tc.live+1 || len(b.groups) != 0 {
						t.Fatalf("probes %d, slots %d", calls, len(b.groups))
					}
					if err := finish(); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Second)
					synctest.Wait()
					return
				}
				l := diskScopeFrom(work).lease
				_ = checkpointDiskWrite(work)
				b.mu.Lock()
				room, _ := b.sampleLocked(l)
				idle := l.writer.idle
				b.mu.Unlock()
				if idle || room != 0 {
					t.Fatalf("idle=%v room=%d", idle, room)
				}
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				_ = finish()
				l.reconcile()
				denied := func() {
					t.Helper()
					if _, err := b.reserve(t.Context(), 1, false, nil); !errors.Is(err, errDiskFull) {
						t.Fatalf("spent quarantined capacity: %v", err)
					}
				}
				denied()
				time.Sleep(2 * diskSampleInterval)
				synctest.Wait()
				if len(b.groups) != 1 || len(b.leases) != 1 || b.monitoring {
					t.Fatal("lost commitment or kept monitor alive")
				}
				before := calls
				time.Sleep(time.Minute)
				synctest.Wait()
				if calls != before {
					t.Fatal("parked checker kept polling")
				}
				recovered = true
				denied() // This sample schedules a recheck, but must not anticipate its result.
				<-rechecking
				denied() // A blocked probe must not hold mu, or let another request spend the grant.
				close(release)
				synctest.Wait()
				if len(b.groups) != 0 || len(b.leases) != 0 {
					t.Fatal("did not reclaim after confirmation")
				}
				claim, err := b.reserve(t.Context(), grant, false, nil)
				if err != nil {
					t.Fatal(err)
				}
				claim.release()
			})
		})
	}
}

func TestMediaGroupQuarantineBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newDiskBudget(func() (int64, error) { return 1 << 20, nil }, 0)
		b.groups = make(chan struct{}, 2)
		gate := make(chan struct{})
		var probes atomic.Int32
		b.probe = func(int) (bool, error) { probes.Add(1); <-gate; return false, nil }
		for i := range 10 {
			dir := t.TempDir()
			work, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), b), dir, 1024)
			if err != nil {
				t.Fatal(err)
			}
			cmd := mediaCommand(work, "true")
			if err := runMediaCommand(work, cmd); !errors.Is(err, errGroupUnresolved) {
				t.Fatal(err)
			}
			if (cmd.Process != nil) != (i < cap(b.groups)) {
				t.Fatalf("command %d bypassed bound", i)
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			_ = finish()
		}
		synctest.Wait()
		if int(probes.Load()) != cap(b.groups) || len(b.leases) != cap(b.groups) {
			t.Fatalf("%d probes, %d leases", probes.Load(), len(b.leases))
		}
		close(gate)
		time.Sleep(time.Minute)
		synctest.Wait()
		b.mu.Lock()
		b.sampleLocked(nil)
		b.mu.Unlock()
		synctest.Wait()
		if len(b.groups) != 0 || len(b.leases) != 0 {
			t.Fatal("stalled probes did not drain")
		}
	})
}

func TestMediaGroupCommandErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newDiskBudget(func() (int64, error) { return 1 << 20, nil }, 0)
		b.probe = func(int) (bool, error) { return false, nil }
		dir := t.TempDir()
		work, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), b), dir, 1024)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = finish(); time.Sleep(time.Second); synctest.Wait() }()
		for _, bin := range []string{filepath.Join(dir, "absent"), "false"} {
			cmd := mediaCommand(work, bin)
			err := runMediaCommand(work, cmd)
			if err == nil || errors.Is(err, errGroupUnresolved) || (cmd.ProcessState != nil) != (bin == "false") || len(b.groups) != 0 {
				t.Fatalf("%s: state=%v err=%v slots=%d", bin, cmd.ProcessState, err, len(b.groups))
			}
		}
	})
}
