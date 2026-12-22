//go:build !unix

package doctor

import "os"

func isDirWritable(_ string, info os.FileInfo) bool {
	return info != nil && info.Mode().Perm()&ownerWritePermMask != 0
}
