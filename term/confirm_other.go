//go:build !unix

package term

import (
	"bufio"
	"context"
	"io"
)

func readLineContext(
	ctx context.Context,
	r io.Reader,
	reader *bufio.Reader,
) (string, error, bool, error) {
	return readLineDeadlineFallback(ctx, r, reader)
}
