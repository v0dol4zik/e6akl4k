package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Linux stat fields 1-52, including signed tpgid and unsigned rsslim.
func fixtureStat(pid, state, pgid string) string {
	return pid + " (a ) name (with) spaces) " + state + " 1 " + pgid + " 77 0 -1 4194304 88 0 0 0 0 0 0 0 20 0 1 0 9286968 6348800 968 18446744073709551615 94796508672000 94796508698545 140737445990592 0 0 0 0 0 0 0 0 0 17 4 0 0 0 0 0 94796508715504 94796508717284 94796899799040 140737445997186 140737445997206 140737445997206 140737445998571 0\n"
}

func statFixture(t *testing.T) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	self := strconv.Itoa(os.Getpid())
	other := strconv.Itoa(os.Getpid() + 1)
	for _, pid := range []string{self, other} {
		if err := os.Mkdir(filepath.Join(root, pid), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, self, "stat"), []byte(fixtureStat(self, "R", "0")), 0600); err != nil {
		t.Fatal(err)
	}
	return root, other, filepath.Join(root, other, "stat")
}

func TestProcessStat(t *testing.T) {
	root, pid, path := statFixture(t)
	valid := fixtureStat(pid, "S", "4242")
	for _, tc := range []struct {
		name, stat string
		live, bad  bool
	}{
		{"live", valid, true, false},
		{"uninterruptible", fixtureStat(pid, "D", "4242"), true, false},
		{"different", fixtureStat(pid, "S", "42"), false, false},
		{"kernel", fixtureStat(pid, "I", "0"), false, false},
		{"zombie", fixtureStat(pid, "Z", "4242"), false, false},
		{"dead", fixtureStat(pid, "X", "4242"), false, false},
		{"invalid", fixtureStat(pid, "S", "invalid"), false, true},
		{"negative", fixtureStat(pid, "S", "-1"), false, true},
		{"limit", fixtureStat(pid, "S", "4194304"), false, true},
		{"overflow", fixtureStat(pid, "S", "4294967296"), false, true},
		{"short", pid + " (writer) S 1 42", false, true},
		{"short_line", pid + " (writer) S 1 42\n", false, true},
		{"missing_tail", strings.TrimSuffix(valid, " 0\n") + "\n", false, true},
		{"invalid_state", fixtureStat(pid, "?", "42"), false, true},
		{"invalid_parent", strings.Replace(valid, " S 1 ", " S x ", 1), false, true},
		{"wrong_pid", fixtureStat("0", "S", "42"), false, true},
		{"missing_open", strings.Replace(valid, " (", " ", 1), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.stat), 0600); err != nil {
				t.Fatal(err)
			}
			live, err := liveGroupMemberIn(root, 4242)
			if live != tc.live || (err != nil) != tc.bad {
				t.Fatalf("live=%v err=%v", live, err)
			}
		})
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if live, err := liveGroupMemberIn(root, 4242); err != nil || live {
		t.Fatalf("disappearance: %v %v", live, err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := liveGroupMemberIn(root, 4242); err == nil {
		t.Fatal("ignored stat read failure")
	}
}

func TestProcessStatQuarantine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const grant = 64 << 10
		root, pid, path := statFixture(t)
		write := func(record string) {
			t.Helper()
			if err := os.WriteFile(path, []byte(record), 0600); err != nil {
				t.Fatal(err)
			}
		}
		write(fixtureStat(pid, "S", "invalid"))
		b := newDiskBudget(func() (int64, error) { return grant, nil }, 0)
		var started, proceed chan struct{}
		b.probe = func(group int) (bool, error) {
			if started != nil {
				close(started)
				<-proceed
			}
			return liveGroupMemberIn(root, group)
		}
		dir := t.TempDir()
		w, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), b), dir, grant)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "audio"), make([]byte, grant), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := mediaCommand(w, "true")
		err = runMediaCommand(w, cmd)
		synctest.Wait()
		if !errors.Is(err, errGroupUnresolved) {
			t.Errorf("malformed record: command returned %v", err)
		}
		l := diskScopeFrom(w).lease
		_ = checkpointDiskWrite(w)
		b.mu.Lock()
		room, _ := b.sampleLocked(l)
		idle := l.writer.idle
		b.mu.Unlock()
		if room != 0 || idle {
			t.Errorf("false allocation credit: room=%d idle=%v", room, idle)
		}
		if err := startDiskWrite(w); !errors.Is(err, errGroupUnresolved) {
			t.Errorf("resume allowed: %v", err)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		_ = finish()
		l.reconcile()
		write(pid + " (writer) S 1 42")
		time.Sleep(time.Second)
		synctest.Wait()
		denied := func() {
			t.Helper()
			claim, e := b.reserve(t.Context(), grant, false, nil)
			defer claim.release()
			if !errors.Is(e, errDiskFull) {
				t.Errorf("full grant readmitted=%v err=%v", claim != nil, e)
			}
		}
		denied()
		if len(b.groups) != 1 || len(b.leases) != 1 {
			t.Fatal("lost quarantine after incomplete recheck")
		}
		write(fixtureStat(pid, "Z", strconv.Itoa(cmd.Process.Pid)))
		time.Sleep(time.Minute)
		started, proceed = make(chan struct{}), make(chan struct{})
		denied()
		<-started
		denied() // Concurrent admission while the recovery scan is still blocked.
		close(proceed)
		synctest.Wait()
		claim, e := b.reserve(t.Context(), grant, false, nil)
		defer claim.release()
		if e != nil || len(b.groups) != 0 {
			t.Fatalf("reclamation: %v slots=%d", e, len(b.groups))
		}
	})
}
