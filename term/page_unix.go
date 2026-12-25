//go:build unix

package term

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
	xterm "golang.org/x/term"
)

var errPagerFailed = errors.New("pager failed")

func runPager(
	ctx context.Context,
	args []string,
	content string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	if fd, ok := lookupTerminalFD(stdout); ok {
		// A pager needs the terminal's foreground, which belongs to the shell here.
		if inBackground(fd) {
			return writeString(stdout, content)
		}

		if origPgid, err := foregroundGroup(fd); err == nil && origPgid > 0 {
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
	// signal.Ignore outlasts signal.Reset, and a pager that inherits an ignored SIGTTOU changes the
	// terminal from the background. An installed handler reverts to the default on exec.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGTTOU)

	continued := make(chan os.Signal, 1)

	signal.Notify(continued, syscall.SIGCONT)
	defer signal.Stop(continued)

	modes, err := xterm.GetState(fd)
	if err != nil {
		return fmt.Errorf("get terminal modes: %w", err)
	}

	job := pagerJob{fd: fd, ownPgid: origPgid, pid: 0, holdsTerminal: true}
	killed := false

	// Registered before the start: a child whose exec fails has already taken the foreground.
	defer func() {
		if !job.holdsTerminal || !xterm.IsTerminal(fd) {
			return
		}

		// A killed pager cannot restore the modes it changed.
		if killed {
			_ = xterm.Restore(fd, modes)
		}

		_ = job.setForeground(origPgid)
	}()

	cmd, stdinPipe, manualHandoff, err := startForegroundPager(ctx, args, fd, stdout, stderr)

	signal.Ignore(syscall.SIGTTOU)

	if err != nil {
		if _, ok := errors.AsType[*exec.Error](err); ok {
			return writeString(stdout, content)
		}

		return fmt.Errorf("start pager: %w", err)
	}

	job.pid = cmd.Process.Pid
	if manualHandoff {
		_ = job.setForeground(job.pid)
	}

	writeDone := feedPagerStdin(stdinPipe, content)
	status, waitErr := job.wait(ctx, continued)

	// job.wait reaped the pager, so Wait only finishes the stream copies and closes the pipes. Its
	// own error reports the released process.
	_ = cmd.Process.Release()
	_ = cmd.Wait()

	<-writeDone

	killed = waitErr != nil || status.Signaled()

	switch {
	case waitErr != nil:
		return waitErr
	case status.Signaled():
		return fmt.Errorf("run pager: %w: %s", errPagerFailed, status.Signal())
	case status.ExitStatus() != 0:
		return fmt.Errorf("run pager: %w: exit status %d", errPagerFailed, status.ExitStatus())
	default:
		return nil
	}
}

// The shell's job is this process's group, which does not include the pager's. Job control reaches
// the shell only when this process mirrors the pager's stops and resumes it.
type pagerJob struct {
	fd            int
	ownPgid       int
	pid           int
	holdsTerminal bool
}

type pagerStatus struct {
	status syscall.WaitStatus
	err    error
}

func (j *pagerJob) wait(
	ctx context.Context,
	continued <-chan os.Signal,
) (syscall.WaitStatus, error) {
	statuses := watchPager(j.pid)

	for {
		var err error

		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-continued:
			err = j.resume()
		case result := <-statuses:
			switch {
			case result.err != nil:
				return 0, fmt.Errorf("wait for pager: %w", result.err)
			case result.status.Exited() || result.status.Signaled():
				// Cancellation may have killed the pager alone before this loop saw it.
				if ctx.Err() != nil {
					_ = unix.Kill(-j.pid, unix.SIGKILL)

					return 0, fmt.Errorf("pager canceled: %w", ctx.Err())
				}

				return result.status, nil
			}

			err = j.stopped(ctx, result.status.StopSignal(), continued)
		}

		if err != nil {
			_ = unix.Kill(-j.pid, unix.SIGKILL)

			// Reap the pager, so it cannot write after this returns.
			for range statuses {
			}

			if ctx.Err() != nil {
				return 0, fmt.Errorf("pager canceled: %w", ctx.Err())
			}

			return 0, err
		}
	}
}

func watchPager(pid int) <-chan pagerStatus {
	statuses := make(chan pagerStatus)

	go func() {
		defer close(statuses)

		for {
			var status syscall.WaitStatus

			_, err := syscall.Wait4(pid, &status, waitUntraced, nil)
			if errors.Is(err, syscall.EINTR) {
				continue
			}

			statuses <- pagerStatus{status: status, err: err}

			if err != nil || status.Exited() || status.Signaled() {
				return
			}
		}
	}()

	return statuses
}

func (j *pagerJob) stopped(
	ctx context.Context,
	signo syscall.Signal,
	continued <-chan os.Signal,
) error {
	// A shell's kill sends SIGTERM before SIGCONT, so stopping again would leave the canceled
	// program suspended.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("pager canceled: %w", err)
	}

	foreground, err := foregroundGroup(j.fd)
	if err != nil {
		return err
	}

	ours := foreground == j.ownPgid || foreground == j.pid

	// The pager touched the terminal before it was handed over.
	if ours && (signo == syscall.SIGTTIN || signo == syscall.SIGTTOU) {
		return j.resume()
	}

	// A session leader's group is orphaned: the kernel discards its terminal stop signals and
	// nothing would resume it, so Ctrl-Z has no effect.
	session, err := unix.Getsid(0)
	if err != nil {
		return fmt.Errorf("get session: %w", err)
	}

	if session == j.ownPgid || signal.Ignored(syscall.SIGTSTP) {
		if ours {
			return j.resume()
		}

		return nil
	}

	if foreground == j.pid {
		if err := j.setForeground(j.ownPgid); err != nil {
			return err
		}
	}

	j.holdsTerminal = false

	// A SIGCONT from before this stop must not resume the pager.
	select {
	case <-continued:
	default:
	}

	if err := unix.Kill(0, unix.SIGTSTP); err != nil {
		return fmt.Errorf("stop process group: %w", err)
	}

	return nil
}

// In the background the pager is continued without the terminal. It stops again when it touches
// the terminal, which stops this process too, so that a later fg sends SIGCONT.
func (j *pagerJob) resume() error {
	foreground, err := foregroundGroup(j.fd)
	if err != nil {
		return err
	}

	j.holdsTerminal = foreground == j.ownPgid || foreground == j.pid

	if foreground == j.ownPgid {
		if err := j.setForeground(j.pid); err != nil {
			return err
		}
	}

	if err := unix.Kill(-j.pid, unix.SIGCONT); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("continue pager: %w", err)
	}

	return nil
}

func (j *pagerJob) setForeground(pgid int) error {
	if err := setForegroundGroup(unix.IoctlSetPointerInt, j.fd, unix.TIOCSPGRP, pgid); err != nil {
		return fmt.Errorf("set foreground process group: %w", err)
	}

	return nil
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
