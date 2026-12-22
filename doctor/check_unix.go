//go:build unix

package doctor

import (
	"os"

	"golang.org/x/sys/unix"
)

func isDirWritable(path string, _ os.FileInfo) bool {
	return unix.Access(path, unix.R_OK|unix.W_OK|unix.X_OK) == nil
}
