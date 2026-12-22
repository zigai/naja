//go:build !unix

package term

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
)

func runPager(
	ctx context.Context,
	args []string,
	content string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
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

	done := make(chan struct{})

	go func() {
		defer close(done)
		defer func() { _ = stdinPipe.Close() }()

		_, _ = io.WriteString(stdinPipe, content)
	}()

	waitErr := cmd.Wait()
	<-done

	if waitErr != nil {
		return fmt.Errorf("run pager: %w", waitErr)
	}

	return nil
}
