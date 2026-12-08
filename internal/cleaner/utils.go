package cleaner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// totalSize calculates the total size of a list of FileEntry objects.
func totalSize(entries []FileEntry) int64 {
	var total int64
	for _, entry := range entries {
		total += entry.Size
	}

	return total
}

// parseDockerSize parses a Docker size string like "1.2GB", "500MB", "0B".
func parseDockerSize(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" || s == "0B" {
		return 0
	}

	multiplier := int64(1)
	switch {
	case strings.HasSuffix(s, "TB"):
		multiplier = 1 << 40
		s = strings.TrimSuffix(s, "TB")
	case strings.HasSuffix(s, "GB"):
		multiplier = 1 << 30
		s = strings.TrimSuffix(s, "GB")
	case strings.HasSuffix(s, "MB"):
		multiplier = 1 << 20
		s = strings.TrimSuffix(s, "MB")
	case strings.HasSuffix(s, "kB"):
		multiplier = 1 << 10
		s = strings.TrimSuffix(s, "kB")
	case strings.HasSuffix(s, "B"):
		s = strings.TrimSuffix(s, "B")
	}

	val, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}

	return int64(val * float64(multiplier))
}

func getPathSize(ctx context.Context, path string) (int64, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}

	cmd := exec.CommandContext(ctx, "du", "-sk", path)

	out, err := cmd.Output()
	if err != nil {
		return 0, err
	}

	// saída: "12345\t/path"
	var sizeKB int64
	_, err = fmt.Sscanf(string(out), "%d", &sizeKB)
	if err != nil {
		return 0, err
	}

	return sizeKB * 1024, nil
}

// PartialSizeError reports that a directory could be measured only in part:
// du printed a total, but some of the tree could not be read. On macOS this is
// typically the privacy protection (TCC) around another app's sandbox data,
// "Operation not permitted" on ~/Library/Containers/<id>/Data, which du skips
// while still counting the rest. Size holds that partial total -- a lower
// bound, possibly a tiny fraction of the real size.
//
// It is an error so that a caller expecting an exact size fails closed by
// default; a caller that can use a lower bound unwraps it with errors.As.
type PartialSizeError struct {
	Path string
	Size int64
	// Reason is du's first complaint, e.g. "du: .../Data: Operation not
	// permitted".
	Reason string
}

func (e *PartialSizeError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("%s could only be partly read", e.Path)
	}
	return fmt.Sprintf("%s could only be partly read (%s)", e.Path, e.Reason)
}

// getPathSizeBestEffort measures path like getPathSize, but does not throw
// away the total du still prints when part of the tree is unreadable: that
// case returns the partial size together with a *PartialSizeError. Any other
// failure -- du not producing a total at all, a cancelled context -- is a
// plain error with a zero size.
func getPathSizeBestEffort(ctx context.Context, path string) (int64, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}

	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, "du", "-sk", path)
	cmd.Stderr = &stderr
	out, runErr := cmd.Output()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}

	reason, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")

	var sizeKB int64
	if _, scanErr := fmt.Sscanf(string(out), "%d", &sizeKB); scanErr != nil {
		if runErr != nil {
			if reason != "" {
				// du's own complaint ("Operation not permitted") says far more
				// than the bare "exit status 1" of the process error.
				return 0, fmt.Errorf("%s: %w", reason, runErr)
			}
			return 0, runErr
		}
		return 0, scanErr
	}

	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			return 0, runErr
		}
		return sizeKB * 1024, &PartialSizeError{Path: path, Size: sizeKB * 1024, Reason: reason}
	}

	return sizeKB * 1024, nil
}

type permissionStatus struct {
	FullDiskAccess bool
	CheckedPaths   map[string]error
}

func checkFullDiskAccess(homedir string) permissionStatus {
	paths := []string{
		filepath.Join(homedir, ".Trash"),
		filepath.Join(homedir, "Library"),
	}

	result := permissionStatus{
		FullDiskAccess: true,
		CheckedPaths:   make(map[string]error),
	}

	for _, p := range paths {
		err := testReadDir(p)
		if err != nil {
			result.CheckedPaths[p] = err

			if isPermissionError(err) {
				result.FullDiskAccess = false
			}
		}
	}

	return result
}

func testReadDir(path string) error {
	_, err := os.ReadDir(path)
	return err
}

func isPermissionError(err error) bool {
	return errors.Is(err, os.ErrPermission)
}
