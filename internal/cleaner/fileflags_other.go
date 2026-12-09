//go:build !darwin

package cleaner

import "io/fs"

// fileFlags reports no flags off macOS: Stat_t has no Flags field there. The
// tool only ships for darwin; this keeps the package building elsewhere, which
// tooling such as govulncheck on Linux CI runners needs.
func fileFlags(fs.FileInfo) (uint32, bool) {
	return 0, false
}
