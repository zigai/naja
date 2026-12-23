//go:build unix

package term

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func readLineContext(
	ctx context.Context,
	r io.Reader,
	reader *bufio.Reader,
) (string, error, bool, error) {
	if fd, ok := lookupRawFD(r); ok && reader.Buffered() == 0 {
		return readLinePollUnix(ctx, fd)
	}

	return readLineDeadlineFallback(ctx, r, reader)
}

func readLinePollUnix(ctx context.Context, fd int) (string, error, bool, error) {
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return "", fmt.Errorf("create poll wakeup pipe: %w", err), false, nil
	}
	defer func() {
		_ = wakeR.Close()
		_ = wakeW.Close()
	}()

	stopWake := make(chan struct{})
	wakeDone := make(chan struct{})

	go func() {
		defer close(wakeDone)

		select {
		case <-ctx.Done():
			_, _ = wakeW.Write([]byte{1})
		case <-stopWake:
		}
	}()

	defer func() {
		close(stopWake)
		<-wakeDone
	}()

	wakeFD := int(wakeR.Fd())

	var (
		line strings.Builder
		buf  [1]byte
	)

	for {
		if ctx.Err() != nil {
			return "", nil, true, fmt.Errorf("confirm canceled: %w", ctx.Err())
		}

		fds := []unix.PollFd{
			{Fd: int32(fd), Events: unix.POLLIN},
			{Fd: int32(wakeFD), Events: unix.POLLIN},
		}

		n, pollErr := unix.Poll(fds, -1)
		if pollErr != nil {
			if errors.Is(pollErr, syscall.EINTR) {
				continue
			}

			return "", fmt.Errorf("poll input: %w", pollErr), false, nil
		}

		if n <= 0 {
			continue
		}

		wakeEvents := fds[1].Revents & (unix.POLLIN | unix.POLLHUP | unix.POLLERR | unix.POLLNVAL)
		if wakeEvents != 0 || ctx.Err() != nil {
			return "", nil, true, fmt.Errorf("confirm canceled: %w", ctx.Err())
		}

		// A closed descriptor reports only POLLNVAL, immediately and on every later poll.
		if fds[0].Revents&unix.POLLNVAL != 0 {
			return line.String(), syscall.EBADF, false, nil
		}

		if fds[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) == 0 {
			continue
		}

		readN, readErr := unix.Read(fd, buf[:])
		if readErr != nil {
			if errors.Is(readErr, syscall.EINTR) || errors.Is(readErr, syscall.EAGAIN) {
				continue
			}

			return line.String(), readErr, false, nil
		}

		if readN == 0 {
			return line.String(), io.EOF, false, nil
		}

		line.WriteByte(buf[0])

		if buf[0] == '\n' {
			return line.String(), nil, false, nil
		}
	}
}

func lookupRawFD(v any) (int, bool) {
	cur := v

	for range maxUnwrapHops {
		if cur == nil {
			return 0, false
		}

		if f, ok := cur.(fdProvider); ok {
			raw := f.Fd()
			if raw == invalidFD {
				return 0, false
			}

			return int(raw), true
		}

		switch u := cur.(type) {
		case readerUnwrapper:
			cur = u.Unwrap()
		case writerUnwrapper:
			cur = u.Unwrap()
		default:
			return 0, false
		}
	}

	return 0, false
}
