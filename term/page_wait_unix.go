//go:build unix && !aix

package term

import "golang.org/x/sys/unix"

const waitUntraced = unix.WUNTRACED
