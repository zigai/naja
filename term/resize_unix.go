//go:build unix

package term

import (
	"context"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// WatchResize listens for SIGWINCH and invokes onResize with the updated terminal dimensions
// for w until ctx is canceled or the returned stop function is called.
func WatchResize(
	ctx context.Context,
	w io.Writer,
	onResize func(width int, height int),
) func() {
	if onResize == nil {
		return func() {}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGWINCH)

	stopCh := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer signal.Stop(sigCh)

		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-sigCh:
				if width, height, ok := Size(w); ok {
					onResize(width, height)
				}
			}
		}
	}()

	var once sync.Once

	return func() {
		once.Do(func() {
			close(stopCh)
			signal.Stop(sigCh)
			<-done
		})
	}
}
