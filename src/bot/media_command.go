package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func mediaCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	if dir := diskScopeFrom(ctx).dir; dir != "" {
		// No CommandContext watcher: only the lifecycle owner may signal.
		cmd := exec.Command(bin, args...)
		cmd.Env = append(cmd.Environ(), "TMPDIR="+dir)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.WaitDelay = 5 * time.Second
		return cmd
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = sync.OnceValue(func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	})
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

const groupShutdownTimeout = time.Second

var errGroupUnresolved = errors.New("media process group quiescence not established")

func runMediaCommand(ctx context.Context, cmd *exec.Cmd) error {
	if err := startDiskWrite(ctx); err != nil {
		return err
	}
	scope := diskScopeFrom(ctx)
	if scope.dir == "" {
		return cmd.Run()
	}
	b, l := scope.budget, scope.lease
	// Reserve cleanup capacity before spawning, not after shutdown fails.
	select {
	case b.groups <- struct{}{}:
	default:
		l.writer.cancel(errGroupUnresolved)
		return context.Cause(ctx)
	}
	// Preserve equal destinations (one os/exec copier). On unresolved return
	// callers must abandon both sinks: a Write may still be in flight.
	stop := make(chan struct{})
	defer close(stop)
	if cmd.Stdout != nil {
		cmd.Stdout = commandStream{stop, cmd.Stdout}
	}
	if cmd.Stderr != nil {
		cmd.Stderr = commandStream{stop, cmd.Stderr}
	}
	if err := cmd.Start(); err != nil {
		<-b.groups
		return err
	}
	shutdown, done := make(chan struct{}), make(chan struct{})
	var result error
	go func() {
		result = b.collectGroup(ctx, cmd, shutdown, stop)
		// A failed collection other than ECHILD cannot authorize recovery.
		if cmd.ProcessState != nil || errors.Is(result, unix.ECHILD) {
			close(done)
		}
	}()
	select {
	case <-ctx.Done():
	case <-shutdown:
	}
	select {
	case <-done:
		if !errors.Is(result, errGroupUnresolved) {
			<-b.groups
			return firstError(context.Cause(ctx), result)
		}
	case <-time.After(groupShutdownTimeout):
	}
	b.mu.Lock()
	l.quarantine = &groupQuarantine{pid: cmd.Process.Pid, initial: done}
	l.writer.cancel(errGroupUnresolved)
	b.mu.Unlock()
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, errGroupUnresolved) {
		return errors.Join(cause, errGroupUnresolved)
	}
	return errGroupUnresolved
}

type commandStream struct {
	stop <-chan struct{}
	dst  io.Writer
}

func (s commandStream) Write(p []byte) (int, error) {
	select {
	case <-s.stop:
		return len(p), nil
	default:
		return s.dst.Write(p)
	}
}

type leaderOps struct {
	observe func(int, int) (bool, error)
	kill    func(int) error
	collect func(*exec.Cmd) error
}

var defaultLeader = leaderOps{
	observe: observeLeader,
	kill:    func(pid int) error { return syscall.Kill(-pid, syscall.SIGKILL) },
	collect: (*exec.Cmd).Wait,
}

func observeLeader(pid, flags int) (bool, error) {
	var info unix.Siginfo
	err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT|flags, nil)
	return info.Signo != 0, err
}

// The sole reaper checks child ownership without collecting. A running
// child or its unreaped zombie pins the PGID until our one Wait below.
func (b *diskBudget) collectGroup(ctx context.Context, cmd *exec.Cmd, shutdown chan<- struct{}, stop <-chan struct{}) error {
	pid := cmd.Process.Pid
	var observed error
	for {
		exited, err := b.leader.observe(pid, unix.WNOHANG)
		if errors.Is(err, unix.EINTR) {
			// A signal storm must not leave a quarantined owner spinning.
			select {
			case <-stop:
			case <-time.After(10 * time.Millisecond):
				continue
			}
		}
		if err != nil || exited || ctx.Err() != nil {
			observed = err
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
	close(shutdown)
	if observed == nil {
		_ = b.leader.kill(pid)
	}
	err := b.leader.collect(cmd)
	if observed != nil || cmd.ProcessState == nil {
		return errors.Join(errGroupUnresolved, err)
	}
	for {
		select {
		case <-stop:
			return errGroupUnresolved
		default:
		}
		if live, e := b.probe(pid); e == nil && !live {
			return err
		}
		select {
		case <-stop:
			return errGroupUnresolved
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// The owner starts reconciliation only after finish detaches the writer.
// A reused PGID can delay reclamation but never receives a signal. Linux
// cannot reuse the ID while any old group member still exists.
type groupQuarantine struct {
	pid     int
	initial <-chan struct{}
	retry   time.Time // under budget.mu; zero while owned by the caller or a checker
}

func (l *diskLease) recheckGroup(q *groupQuarantine) {
	b := l.budget
	// Never overlap a stalled probe or leave another goroutine waiting for it.
	quiet := false
	select {
	case <-q.initial:
		live, err := b.probe(q.pid)
		quiet = err == nil && !live
	default:
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if !quiet {
		// Park without a goroutine. Further budget samples can retry at most
		// once per five seconds. Without demand the full grant stays parked.
		q.retry = time.Now().Add(5 * time.Second)
		return
	}
	l.quarantine = nil
	l.reapLocked()
	<-b.groups
}

func liveGroupMember(group int) (bool, error) {
	return liveGroupMemberIn("/proc", group)
}

func liveGroupMemberIn(root string, group int) (bool, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false, err
	}
	self := strconv.Itoa(os.Getpid())
	visible := false
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(root, entry.Name(), "stat"))
		if os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) {
			continue // exited during scan
		}
		if err != nil {
			return false, err
		}
		pgid, state, err := parseProcessStat(entry.Name(), string(stat))
		if err != nil {
			return false, err
		}
		visible = visible || entry.Name() == self
		if pgid == group && state != 'Z' && state != 'X' && state != 'x' {
			return true, nil
		}
	}
	if !visible {
		return false, errors.New("process list unavailable")
	}
	return false, nil
}

var errInvalidProcessStat = errors.New("invalid process stat")

// Linux proc_pid_stat(5): comm can itself contain spaces, ')' and newlines.
// Since Linux 3.5 the record runs through exit_code (52); accept appended
// fields, but never trust a numeric prefix of a short read as a complete PGID.
func parseProcessStat(pid, record string) (int, byte, error) {
	end := strings.LastIndexByte(record, ')')
	if !strings.HasPrefix(record, pid+" (") || end < len(pid)+2 || !strings.HasPrefix(record[end:], ") ") || !strings.HasSuffix(record, "\n") {
		return 0, 0, errInvalidProcessStat
	}
	fields := strings.Split(record[end+2:len(record)-1], " ")
	if len(fields) < 50 || len(fields[0]) != 1 || !strings.ContainsRune("RSDZTtXxKWPI", rune(fields[0][0])) {
		return 0, 0, errInvalidProcessStat
	}
	// Parent and group may be zero (e.g. kernel threads). Linux PID_MAX_LIMIT
	// is 2^22; pid_max is exclusive, not necessarily the current runtime limit.
	_, err := strconv.ParseUint(fields[1], 10, 22)
	if err != nil {
		return 0, 0, errInvalidProcessStat
	}
	group, err := strconv.ParseUint(fields[2], 10, 22)
	if err != nil {
		return 0, 0, errInvalidProcessStat
	}
	// Remaining proc stat fields are decimal, including negative values and
	// unsigned longs which need not fit in int64.
	for _, field := range fields[3:] {
		if _, err := strconv.ParseUint(strings.TrimPrefix(field, "-"), 10, 64); err != nil {
			return 0, 0, errInvalidProcessStat
		}
	}
	return int(group), fields[0][0], nil
}
