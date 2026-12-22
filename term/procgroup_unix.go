//go:build unix

package term

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// DefaultProcessGrace is the default grace period between SIGTERM and SIGKILL in RunProcessGroup.
const DefaultProcessGrace = 500 * time.Millisecond

const (
	pgidPollInterval = 5 * time.Millisecond
	sigkillWaitLimit = 500 * time.Millisecond
)

var errNilCmd = errors.New("command cannot be nil")

// RunProcessGroup runs cmd in its own process group and terminates the entire process group
// on ctx cancellation (SIGTERM followed by SIGKILL after DefaultProcessGrace).
func RunProcessGroup(ctx context.Context, cmd *exec.Cmd) error {
	return RunProcessGroupWithGrace(ctx, cmd, DefaultProcessGrace)
}

type procGroupResult struct {
	err error
}

// RunProcessGroupWithGrace runs cmd in its own process group and terminates the entire process
// group on ctx cancellation, waiting up to grace between SIGTERM and SIGKILL.
func RunProcessGroupWithGrace(
	ctx context.Context,
	cmd *exec.Cmd,
	grace time.Duration,
) error {
	if cmd == nil {
		return errNilCmd
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("process group canceled: %w", err)
	}

	attr := &syscall.SysProcAttr{Setpgid: true}

	if cmd.SysProcAttr != nil {
		cloned := *cmd.SysProcAttr
		cloned.Setpgid = true
		attr = &cloned
	}

	cmd.SysProcAttr = attr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start process group: %w", err)
	}

	pgid := cmd.Process.Pid
	waitCh := make(chan procGroupResult, 1)

	go func() {
		waitCh <- procGroupResult{err: cmd.Wait()}
	}()

	select {
	case res := <-waitCh:
		if res.err != nil {
			return fmt.Errorf("wait process group: %w", res.err)
		}

		return nil
	case <-ctx.Done():
		terminateProcessGroup(pgid, grace, waitCh)

		return fmt.Errorf("process group canceled: %w", ctx.Err())
	}
}

func terminateProcessGroup(pgid int, grace time.Duration, waitCh <-chan procGroupResult) {
	deadline := time.Now().Add(max(grace, 0))

	_ = unix.Kill(-pgid, unix.SIGTERM)

	leaderExited := false

	if grace > 0 {
		timer := time.NewTimer(grace)

		select {
		case <-waitCh:
			timer.Stop()

			leaderExited = true
		case <-timer.C:
		}
	}

	if !leaderExited {
		_ = unix.Kill(-pgid, unix.SIGKILL)

		<-waitCh
	} else {
		waitGroupExit(pgid, time.Until(deadline))
	}

	if unix.Kill(-pgid, 0) == nil {
		_ = unix.Kill(-pgid, unix.SIGKILL)
		waitGroupExit(pgid, sigkillWaitLimit)
	}
}

func waitGroupExit(pgid int, timeout time.Duration) {
	if timeout <= 0 {
		return
	}

	deadline := time.Now().Add(timeout)
	for unix.Kill(-pgid, 0) == nil {
		if time.Now().After(deadline) {
			return
		}

		time.Sleep(pgidPollInterval)
	}
}
