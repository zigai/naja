//go:build unix

package term

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
	xterm "golang.org/x/term"
)

func runPager(
	ctx context.Context,
	args []string,
	content string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	if fd, ok := lookupTerminalFD(stdout); ok {
		if origPgid, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP); err == nil && origPgid > 0 {
			return runPagerForeground(ctx, args, fd, origPgid, content, stdout, stderr)
		}
	}

	return runPagerDirect(ctx, args, content, stdout, stderr)
}

func runPagerDirect(
	ctx context.Context,
	args []string,
	content string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // user-configured $PAGER
	cmd.Stdout = unwrapStdFileWriter(stdout)
	cmd.Stderr = unwrapStdFileWriter(stderr)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("create pager stdin pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()

		if _, ok := errors.AsType[*exec.Error](err); ok {
			return writeString(stdout, content)
		}

		return fmt.Errorf("start pager: %w", err)
	}

	writeDone := feedPagerStdin(stdinPipe, content)
	waitErr := cmd.Wait()

	<-writeDone

	if waitErr != nil {
		return fmt.Errorf("run pager: %w", waitErr)
	}

	return nil
}

func runPagerForeground(
	ctx context.Context,
	args []string,
	fd int,
	origPgid int,
	content string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	signal.Ignore(syscall.SIGTTOU)
	defer signal.Reset(syscall.SIGTTOU)

	cmd, stdinPipe, manualHandoff, err := startForegroundPager(ctx, args, fd, stdout, stderr)
	if err != nil {
		if _, ok := errors.AsType[*exec.Error](err); ok {
			return writeString(stdout, content)
		}

		return fmt.Errorf("start pager: %w", err)
	}

	pgid := cmd.Process.Pid
	if manualHandoff {
		_ = unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, pgid)
	}

	defer func() {
		if xterm.IsTerminal(fd) {
			_ = unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, origPgid)
		}
	}()

	writeDone := feedPagerStdin(stdinPipe, content)

	waitCh := make(chan error, 1)

	go func() {
		waitCh <- cmd.Wait()
	}()

	select {
	case waitErr := <-waitCh:
		<-writeDone

		if waitErr != nil {
			return fmt.Errorf("run pager: %w", waitErr)
		}

		return nil
	case <-ctx.Done():
		_ = unix.Kill(-pgid, unix.SIGKILL)

		// Drain both goroutines before returning so the pager cannot write after exit.
		waitErr := <-waitCh
		_ = waitErr

		<-writeDone

		return fmt.Errorf("pager canceled: %w", ctx.Err())
	}
}

func startForegroundPager(
	ctx context.Context,
	args []string,
	fd int,
	stdout io.Writer,
	stderr io.Writer,
) (*exec.Cmd, io.WriteCloser, bool, error) {
	// Prefer atomic kernel foreground handoff via SysProcAttr{Foreground: true, Ctty: fd}
	// to avoid the Start() -> TIOCSPGRP race; fall back to Setpgid if Ctty is not controlling.
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // user-configured $PAGER
	cmd.Stdout = unwrapStdFileWriter(stdout)
	cmd.Stderr = unwrapStdFileWriter(stderr)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Foreground: true,
		Ctty:       fd,
	}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, false, fmt.Errorf("open pager stdin: %w", err)
	}

	startErr := cmd.Start()
	if startErr == nil {
		return cmd, stdinPipe, false, nil
	}

	_ = stdinPipe.Close()

	if !errors.Is(startErr, syscall.EPERM) && !errors.Is(startErr, syscall.ENOTTY) &&
		!errors.Is(startErr, syscall.EINVAL) {
		return nil, nil, false, fmt.Errorf("start pager: %w", startErr)
	}

	//nolint:gosec // user-configured $PAGER
	fallback := exec.CommandContext(ctx, args[0], args[1:]...)
	fallback.Stdout = unwrapStdFileWriter(stdout)
	fallback.Stderr = unwrapStdFileWriter(stderr)
	fallback.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	fbPipe, err := fallback.StdinPipe()
	if err != nil {
		return nil, nil, false, fmt.Errorf("open fallback pager stdin: %w", err)
	}

	if err := fallback.Start(); err != nil {
		_ = fbPipe.Close()
		return nil, nil, false, fmt.Errorf("start fallback pager: %w", err)
	}

	return fallback, fbPipe, true, nil
}

func feedPagerStdin(pipe io.WriteCloser, content string) <-chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer func() { _ = pipe.Close() }()

		// Ignore EPIPE / ErrClosedPipe when the user exits the pager early (e.g. pressing 'q').
		_, _ = io.WriteString(pipe, content)
	}()

	return done
}
