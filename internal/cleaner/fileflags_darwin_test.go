package cleaner

import "syscall"

// setFileFlags sets the BSD file flags (chflags) of path.
func setFileFlags(path string, flags uint32) error {
	return syscall.Chflags(path, int(flags))
}
