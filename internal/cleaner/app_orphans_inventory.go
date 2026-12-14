package cleaner

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// embeddedBundleExts are the bundle types an application ships inside itself
// that get their own bundle identifier -- and therefore their own sandbox
// container or preferences domain. An app extension (a widget, a share
// sheet, a Finder Sync or network tunnel extension) is an .appex, an XPC
// service an .xpc, a driver or network filter a .systemextension, and a login
// item or helper an .app. All of them belong to the enclosing application:
// while it is installed, their data is not orphaned.
var embeddedBundleExts = map[string]bool{
	".app":             true,
	".appex":           true,
	".xpc":             true,
	".systemextension": true,
}

// appInventory is everything App Orphans knows about the applications that
// are installed right now. Every lookup is case-insensitive: a preferences
// domain does not always keep the bundle identifier's capitalization.
type appInventory struct {
	// ids holds the lowercase bundle identifier of every installed app and of
	// every bundle embedded in one (see embeddedBundleExts).
	ids map[string]struct{}
	// vendors holds the lowercase first two components ("com.raycast") of
	// every third-party identifier in ids.
	vendors map[string]struct{}
	// names holds every installed app's normalized file name ("CopyQ.app" ->
	// "copyq"), for data an app files under a domain unrelated to its bundle
	// identifier.
	names map[string]struct{}
	// incomplete is set when part of the search could not be read, so an
	// installed application may be missing from the inventory. Nothing is
	// then reported as safe to delete.
	incomplete bool
	warnings   []error
}

func newAppInventory() *appInventory {
	return &appInventory{
		ids:     map[string]struct{}{},
		vendors: map[string]struct{}{},
		names:   map[string]struct{}{},
	}
}

func (inv *appInventory) addBundle(bundleID string) {
	id := strings.ToLower(strings.TrimSpace(bundleID))
	if id == "" {
		return
	}
	inv.ids[id] = struct{}{}
	if vendor, ok := orphanVendorKey(id); ok && !strings.Contains(id, ".apple.") && !strings.HasPrefix(id, "com.apple") {
		inv.vendors[vendor] = struct{}{}
	}
}

func (inv *appInventory) addAppName(appPath string) {
	name := normalizeAppName(strings.TrimSuffix(filepath.Base(appPath), filepath.Ext(appPath)))
	if len(name) >= minOrphanNameLen && !genericBundleNames[name] {
		inv.names[name] = struct{}{}
	}
}

// owner returns the installed identifier that owns id: the identifier itself,
// or one it extends ("com.microsoft.VSCode.ShipIt" belongs to
// "com.microsoft.VSCode"). The longest owning identifier wins.
func (inv *appInventory) owner(id string) (string, bool) {
	lower := strings.ToLower(id)
	if _, ok := inv.ids[lower]; ok {
		return lower, true
	}
	for {
		i := strings.LastIndexByte(lower, '.')
		if i <= 0 {
			return "", false
		}
		lower = lower[:i]
		if strings.Count(lower, ".") < 1 {
			// A bare vendor ("com.acme") is never an application's identifier;
			// sharing one is handled as weaker evidence by sameVendor.
			return "", false
		}
		if _, ok := inv.ids[lower]; ok {
			return lower, true
		}
	}
}

// sameVendor reports whether an installed application shares id's vendor
// ("com.raycast.shared" next to an installed "com.raycast.macos").
func (inv *appInventory) sameVendor(id string) bool {
	vendor, ok := orphanVendorKey(strings.ToLower(id))
	if !ok {
		return false
	}
	_, found := inv.vendors[vendor]
	return found
}

// nameMatch returns the installed app name one of id's components (after the
// vendor) matches: CopyQ is installed as "io.github.hluk.CopyQ" but keeps its
// settings in "com.copyq.copyq".
func (inv *appInventory) nameMatch(id string) (string, bool) {
	parts := strings.Split(strings.ToLower(id), ".")
	for _, part := range parts[1:] {
		name := normalizeAppName(part)
		if len(name) < minOrphanNameLen || genericBundleNames[name] {
			continue
		}
		if _, ok := inv.names[name]; ok {
			return name, true
		}
	}
	return "", false
}

// minOrphanNameLen keeps two-letter names ("qq", "vm") from matching
// unrelated domains.
const minOrphanNameLen = 3

// orphanVendorKey returns the first two components of a reverse-DNS
// identifier.
func orphanVendorKey(id string) (string, bool) {
	parts := strings.SplitN(id, ".", 3)
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	return parts[0] + "." + parts[1], true
}

// buildAppInventory lists the installed applications: every app under the
// search roots, plus every app Spotlight knows about anywhere else (a game in
// Steam's library, an app built into Xcode's DerivedData, Setapp), and every
// bundle embedded in any of them.
func (c *AppOrphansCleaner) buildAppInventory(ctx context.Context) (*appInventory, error) {
	inv := newAppInventory()
	walked := map[string]bool{}

	for _, root := range c.appSearchRoots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := c.walkApps(ctx, root, inv, walked); err != nil {
			return nil, err
		}
	}

	if c.spotlightApps != nil {
		paths, err := c.spotlightApps(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Spotlight can be disabled or still indexing. The roots above were
			// still searched, so the scan goes on, but an app installed
			// elsewhere could now be missed: say so, and report nothing as
			// safe.
			inv.incomplete = true
			inv.warnings = append(inv.warnings, fmt.Errorf("could not ask Spotlight for installed applications, so apps outside /Applications may be missed: %w", err))
		}
		for _, path := range paths {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !isSpotlightAppCandidate(path, c.homeDir) || walked[path] || insideWalkedApp(path, walked) {
				continue
			}
			if err := c.walkApps(ctx, path, inv, walked); err != nil {
				return nil, err
			}
		}
	}

	return inv, nil
}

// walkApps records every bundle under root: each application, and the bundles
// embedded in it. It descends into bundles on purpose -- that is where
// extensions and helpers live.
func (c *AppOrphansCleaner) walkApps(ctx context.Context, root string, inv *appInventory, walked map[string]bool) error {
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			// An unreadable folder may hide an installed application.
			inv.incomplete = true
			inv.warnings = append(inv.warnings, fmt.Errorf("could not fully list installed applications: %w", err))
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !d.IsDir() {
			return nil
		}
		ext := filepath.Ext(path)
		if !embeddedBundleExts[ext] {
			return nil
		}
		if ext == ".app" {
			walked[path] = true
			inv.addAppName(path)
		}
		bundleID, readErr := c.bundleIDReader(ctx, filepath.Join(path, "Contents", "Info.plist"))
		if readErr == nil {
			inv.addBundle(bundleID)
		}
		return nil
	})
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// isSpotlightAppCandidate filters what Spotlight reports down to apps that
// count as installed: not one sitting in a Trash (the user is getting rid of
// it), and not one inside a backup.
func isSpotlightAppCandidate(path, homeDir string) bool {
	if !filepath.IsAbs(path) || filepath.Ext(path) != ".app" {
		return false
	}
	if strings.Contains(path, "/.Trash/") || strings.Contains(path, "/.Trashes/") {
		return false
	}
	if strings.HasPrefix(path, "/Volumes/") && strings.Contains(path, "Backups.backupdb") {
		return false
	}
	return true
}

// insideWalkedApp reports whether path lies inside an application already
// walked (Spotlight also lists the helper apps embedded in a bundle).
func insideWalkedApp(path string, walked map[string]bool) bool {
	for dir := filepath.Dir(path); dir != "/" && dir != "."; dir = filepath.Dir(dir) {
		if walked[dir] {
			return true
		}
	}
	return false
}

// spotlightInstalledApps asks Spotlight for every application bundle it has
// indexed.
func spotlightInstalledApps(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, "mdfind", "-0", "kMDItemContentType == 'com.apple.application-bundle'").Output()
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, p := range bytes.Split(out, []byte{0}) {
		if s := strings.TrimSpace(string(p)); s != "" {
			paths = append(paths, s)
		}
	}
	return paths, nil
}
