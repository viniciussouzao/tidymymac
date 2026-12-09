package cleaner

import (
	"io/fs"
	"syscall"
)

// fileFlags returns the BSD file flags (chflags) of info, and whether this
// platform reports them.
func fileFlags(info fs.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Flags, true
}
