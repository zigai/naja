//go:build !unix

package term

import (
	"errors"
	"io"
	"os"
)

// ErrNoControllingTTY indicates a controlling terminal could not be opened for split interactive I/O.
var ErrNoControllingTTY = errors.New("controlling terminal is unavailable")

// TTYIO describes resolved terminal streams for hybrid CLI + TUI commands.
type TTYIO struct {
	In          io.Reader
	Out         io.Writer
	Close       func() error
	Interactive bool
	Split       bool
}

// OpenTTY is unsupported on non-Unix platforms.
func OpenTTY() (*os.File, error) {
	return nil, ErrNoControllingTTY
}

func inBackground(int) bool {
	return false
}

// SplitIO resolves interactive TTY streams for hybrid CLI + TUI commands.
func SplitIO(stdin io.Reader, stdout io.Writer) TTYIO {
	in := stdin
	if in == nil {
		in = os.Stdin
	}

	out := stdout
	if out == nil {
		out = os.Stdout
	}

	interactive := IsTerminal(in) && IsTerminal(out)

	return TTYIO{
		In:          in,
		Out:         out,
		Close:       func() error { return nil },
		Interactive: interactive,
		Split:       false,
	}
}
