//go:build !darwin

package cleaner

import "errors"

// setFileFlags is unsupported off macOS; tests that need it skip.
func setFileFlags(string, uint32) error {
	return errors.ErrUnsupported
}
