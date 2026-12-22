//go:build !unix

package term

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

// DefaultProcessGrace is the default grace period between cancellation and forced kill.
const DefaultProcessGrace = 500 * time.Millisecond

var errNilCmd = errors.New("command cannot be nil")

// RunProcessGroup runs cmd and kills it if ctx is canceled.
func RunProcessGroup(ctx context.Context, cmd *exec.Cmd) error {
	return RunProcessGroupWithGrace(ctx, cmd, DefaultProcessGrace)
}

// RunProcessGroupWithGrace runs cmd and kills it if ctx is canceled.
func RunProcessGroupWithGrace(
	ctx context.Context,
	cmd *exec.Cmd,
	_ time.Duration,
) error {
	if cmd == nil {
		return errNilCmd
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("process group canceled: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start process group: %w", err)
	}

	waitCh := make(chan error, 1)

	go func() {
		waitCh <- cmd.Wait()
	}()

	select {
	case err := <-waitCh:
		if err != nil {
			return fmt.Errorf("wait process group: %w", err)
		}

		return nil
	case <-ctx.Done():
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}

		<-waitCh

		return fmt.Errorf("process group canceled: %w", ctx.Err())
	}
}
