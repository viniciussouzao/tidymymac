package cleaner

import (
	"context"
	"errors"
	"syscall"
)

// Elevated bundle removal.
//
// An application installed in /Applications from the App Store (or by a
// .pkg installer) belongs to root, so this process cannot remove it. Instead
// of escalating the whole uninstall, the interactive callers (the TUI and
// `uninstall --prompt-sudo`) remove *only the bundle* through the elevated
// helper (internal/elevate's app-bundle job) before Clean runs. Clean then
// finds the bundle already gone, which counts as removed, and cleans the
// leftovers in ~/Library as the user, exactly as for a user-owned bundle. If
// the elevation is declined or fails, the bundle is still there, and Clean's
// own bundle-first rule keeps the leftovers as before.

// BundleRemovalNeedsElevation reports whether entries include the target's
// own bundle and this process lacks the permission to remove it -- the
// root-owned bundle case that the elevated helper can finish. It is
// read-only. A bundle that is undeletable for any other reason (an immutable
// flag, which binds root as well) is not reported: elevating would not help.
func (c *AppUninstaller) BundleRemovalNeedsElevation(ctx context.Context, entries []FileEntry) (FileEntry, bool) {
	idx := c.bundleEntryIndex(entries)
	if idx < 0 {
		return FileEntry{}, false
	}
	entry := entries[idx]
	err := checkBundleRemovable(ctx, entry)
	if err == nil || !errors.Is(err, syscall.EACCES) {
		return FileEntry{}, false
	}
	return entry, true
}

// SetBundleElevation tells the uninstaller that its caller will remove a
// root-owned bundle with elevated privileges before an executing Clean.
// It only changes the dry-run preview: a bundle that needs elevation is then
// shown as removable (as it will be, once the user authenticates) instead of
// as a failure that keeps every leftover. An executing Clean is unaffected --
// it judges the bundle as it finds it, so a declined or failed elevation
// still keeps the leftovers.
func (c *AppUninstaller) SetBundleElevation(enabled bool) {
	c.bundleElevation = enabled
}

// CheckAppBundleRemovable is the read-only preflight Clean runs before
// removing a bundle, exported for the elevated helper, which must refuse a
// bundle that is only partly removable rather than leave it half-deleted.
func CheckAppBundleRemovable(ctx context.Context, bundlePath string) error {
	return checkBundleRemovable(ctx, FileEntry{Path: bundlePath, IsDir: true})
}

// RemoveAppBundle removes a bundle directory. An already missing bundle
// counts as removed. Exported for the elevated helper, which runs it only
// after its own checks and CheckAppBundleRemovable have passed.
func RemoveAppBundle(bundlePath string) error {
	return removeEntry(FileEntry{Path: bundlePath, IsDir: true})
}

// IsValidThirdPartyBundleID reports whether id is a well-formed, non-Apple
// reverse-DNS bundle identifier -- the same rule DiscoverInstalledApps uses
// to decide what can be uninstalled at all.
func IsValidThirdPartyBundleID(id string) bool {
	return isValidThirdPartyBundleID(id)
}
