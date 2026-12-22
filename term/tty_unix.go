//go:build unix

package term

import (
	"errors"
	"fmt"
	"io"
	"os"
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
