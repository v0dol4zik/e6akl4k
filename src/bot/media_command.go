package main

import (
	"context"
	"errors"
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
	cmd := exec.CommandContext(ctx, bin, args...)
	if dir := diskScopeFrom(ctx).dir; dir != "" {
		cmd.Env = append(cmd.Environ(), "TMPDIR="+dir)
	}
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

func runMediaCommand(ctx context.Context, cmd *exec.Cmd) error {
	if err := startDiskWrite(ctx); err != nil {
		return err
	}
	if diskScopeFrom(ctx).dir == "" {
		return cmd.Run()
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Keep the exited leader unreaped so the group ID cannot be reused while
	// we stop and wait for descendants that don't hold the command's pipes.
	pid := cmd.Process.Pid
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, syscall.EINTR) {
			if err != nil {
				return errors.Join(err, cmd.Wait())
			}
			break
		}
	}
	_ = cmd.Cancel()
	for liveGroupMember(pid) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := cmd.Wait(); err != nil {
		return firstError(context.Cause(ctx), err)
	}
	return nil
}

func liveGroupMember(group int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true // Cannot establish quiescence while /proc is unreadable.
	}
	pgid := strconv.Itoa(group)
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue // Processes can exit during the scan; other users can be hidden.
		}
		status := string(stat)
		fields := strings.Fields(status[strings.LastIndexByte(status, ')')+1:])
		if len(fields) >= 3 && fields[2] == pgid && fields[0] != "Z" && fields[0] != "X" {
			return true
		}
	}
	return false
}
