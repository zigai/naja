//go:build unix

package term

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"golang.org/x/sys/unix"
)

// ErrNoControllingTTY indicates /dev/tty could not be opened for interactive terminal I/O.
var ErrNoControllingTTY = errors.New("controlling terminal /dev/tty is unavailable")

// TTYIO describes resolved terminal streams for hybrid CLI + TUI commands.
type TTYIO struct {
	In          io.Reader
	Out         io.Writer
	Close       func() error
	Interactive bool
	Split       bool
}

// OpenTTY opens the controlling terminal (/dev/tty) for read/write interactive I/O.
func OpenTTY() (*os.File, error) {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoControllingTTY, err)
	}

	if !IsTerminal(f) {
		_ = f.Close()
		return nil, ErrNoControllingTTY
	}

	return f, nil
}

// TIOCGPGRP fails for a terminal that does not control this process, and reports no process group
// for a pty master without a session. Job control applies to neither.
func inBackground(fd int) bool {
	foreground, err := foregroundGroup(fd)
	if err != nil || foreground <= 0 {
		return false
	}

	own, err := unix.Getpgid(0)

	return err == nil && own != foreground
}

// The kernel writes a 32-bit pid_t to the start of the int that IoctlGetInt returns, which is its
// high half on 64-bit big-endian targets such as AIX.
func foregroundGroup(fd int) (int, error) {
	value, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil {
		return 0, fmt.Errorf("get foreground process group: %w", err)
	}

	if value > math.MaxInt32 {
		value >>= 32
	}

	return value, nil
}

// x/sys takes the ioctl request as int on AIX and Solaris and as uint elsewhere. AIX's TIOCSPGRP
// has its high bit set, so it fits int only when converted at run time.
func setForegroundGroup[R int | uint](
	ioctl func(int, R, int) error,
	fd int,
	request uint64,
	pgid int,
) error {
	return ioctl(fd, R(request), pgid)
}

// SplitIO resolves interactive TTY streams for hybrid CLI + TUI commands. When both stdin and
// stdout are terminals, it returns them directly. When either is piped or redirected, it attempts
// to open /dev/tty so interactive UIs can run on the terminal while leaving stdout/stdin clean.
func SplitIO(stdin io.Reader, stdout io.Writer) TTYIO {
	in := stdin
	if in == nil {
		in = os.Stdin
	}

	out := stdout
	if out == nil {
		out = os.Stdout
	}

	if IsTerminal(in) && IsTerminal(out) {
		return TTYIO{
			In:          in,
			Out:         out,
			Close:       func() error { return nil },
			Interactive: true,
			Split:       false,
		}
	}

	tty, err := OpenTTY()
	if err != nil {
		return TTYIO{
			In:          in,
			Out:         out,
			Close:       func() error { return nil },
			Interactive: false,
			Split:       false,
		}
	}

	return TTYIO{
		In:          tty,
		Out:         tty,
		Close:       tty.Close,
		Interactive: true,
		Split:       true,
	}
}
