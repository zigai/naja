//go:build !unix

package term

import (
	"context"
	"io"
)

// WatchResize is a no-op on platforms without SIGWINCH.
func WatchResize(
	_ context.Context,
	_ io.Writer,
	_ func(width int, height int),
) func() {
	return func() {}
}
