package cleaner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/viniciussouzao/tidymymac/pkg/utils"
)

// appUninstallLibraryDirs is a superset of appOrphanLibraryDirs: uninstalling a
// known application also justifies looking at the user's LaunchAgents and at
// Group Containers, which the orphan scan deliberately leaves alone.
var appUninstallLibraryDirs = []string{
	"Application Support",
	"Caches",
	"Containers",
	"Preferences",
	"Logs",
	"Saved Application State",
	"HTTPStorages",
	"WebKit",
	"LaunchAgents",
	"Group Containers",
}

// libraryRootContainers and libraryRootGroupContainers are distinct roots: a
// Group Container lives under ~/Library/Group Containers, an app's own sandbox
// container under ~/Library/Containers. No candidate can come from both, which
// is why rawCandidate never carries shared and isContainerData at once.
const (
	libraryRootContainers      = "Containers"
	libraryRootGroupContainers = "Group Containers"
)

// rawCandidate is a candidate path plus the evidence that linked it to the
// target, before any scoring happens. It is either a leftover under ~/Library
// or the target's own .app bundle.
type rawCandidate struct {
	entry  FileEntry
	reason MatchReason
	shared bool // true iff the path lives under Group Containers
	// isContainerData is true iff the path is the app's own sandbox container
	// (~/Library/Containers/<id>), which can hold user documents and is
	// therefore never scored Safe. Group Containers are covered by shared.
	isContainerData bool
}

// DiscoverInstalledApps lists the third-party applications found under the
// given search roots. Empty searchRoots falls back to defaultAppSearchRoots.
// Bundles whose identifier cannot be read, or that are not valid third-party
// identifiers, are skipped rather than reported as errors.
func DiscoverInstalledApps(ctx context.Context, searchRoots []string, bundleIDReader func(context.Context, string) (string, error)) ([]AppTarget, error) {
	if bundleIDReader == nil {
		bundleIDReader = readAppBundleID
	}
	if len(searchRoots) == 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			home = ""
		}
		searchRoots = defaultAppSearchRoots(home)
	}

	var (
		apps    []AppTarget
		seen    = map[string]struct{}{}
		firstEr error
	)

	for _, root := range searchRoots {
		if err := ctx.Err(); err != nil {
			return apps, err
		}

		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsPermission(err) {
					if firstEr == nil {
						firstEr = err
					}
					return fs.SkipDir
				}
				return nil
			}
			if ctx.Err() != nil {
				return fs.SkipAll
			}
			if !d.IsDir() || filepath.Ext(path) != ".app" {
				return nil
			}

			bundleID, readErr := bundleIDReader(ctx, filepath.Join(path, "Contents", "Info.plist"))
			if readErr != nil || !isValidThirdPartyBundleID(bundleID) {
				return fs.SkipDir
			}
			if _, ok := seen[path]; ok {
				return fs.SkipDir
			}
			seen[path] = struct{}{}

			apps = append(apps, AppTarget{
				BundlePath: path,
				BundleID:   bundleID,
				Name:       strings.TrimSuffix(filepath.Base(path), ".app"),
			})
			return fs.SkipDir
		})
		if err != nil && !os.IsNotExist(err) && firstEr == nil {
			firstEr = err
		}
	}

	return apps, firstEr
}

// appBundleCandidate turns the target's own .app bundle into a removal
// candidate, so uninstalling actually removes the application and not only the
// traces it left behind. It returns ok == false when the target has no bundle
// path or the bundle is no longer on disk. It is read-only: nothing but
// os.Lstat and the size fetcher touches the filesystem.
//
// It is deliberately separate from findLeftoverCandidates, which stays a walk
// of ~/Library and nothing else.
func appBundleCandidate(ctx context.Context, target AppTarget, pathSizeFetcher func(context.Context, string) (int64, error)) (rawCandidate, bool) {
	path := strings.TrimSpace(target.BundlePath)
	if path == "" {
		return rawCandidate{}, false
	}

	// Lstat, not Stat: a symlinked "bundle" must be reported as the link it is,
	// so Clean unlinks it instead of recursing into whatever it points at.
	info, err := os.Lstat(path)
	if err != nil {
		return rawCandidate{}, false
	}

	isDir := info.IsDir()
	size := info.Size()
	if isDir && pathSizeFetcher != nil {
		measured, sizeErr := pathSizeFetcher(ctx, path)
		var partial *PartialSizeError
		switch {
		case sizeErr == nil:
			size = measured
		case errors.As(sizeErr, &partial):
			size = partial.Size
		}
		// A failed measurement is not a reason to hide the application from the
		// uninstall list; the entry is kept with the stat-reported size.
	}

	reason := newMatchReason(matchSourceAppBundleItself)
	reason.Detail = path

	return rawCandidate{
		entry: FileEntry{
			Path:     path,
			Size:     size,
			IsDir:    isDir,
			ModTime:  info.ModTime(),
			Category: CategoryAppUninstall,
		},
		reason: reason,
		// The bundle is neither shared with another app nor sandbox container
		// data: it is program code, the exact thing the user asked to remove.
		shared:          false,
		isContainerData: false,
	}, true
}

// findLeftoverCandidates walks the known Library roots and returns every item
// that matches the target by one of the evidence heuristics. It is read-only.
//
// Nothing it decides to leave out because of a measurement problem disappears
// silently: warnings carries one entry per such item, and one per item that is
// offered with only a partial (lower-bound) size because part of it could not
// be read -- typically another app's sandbox data behind macOS privacy
// protection, which this process can neither size nor, in all likelihood,
// delete without Full Disk Access.
//
// otherApps are the *other* installed applications (never the target itself).
// An item that one of them owns more specifically than the target does is not
// a leftover of the target, whatever else it matches -- see ownedByOtherApp.
func (c *AppUninstaller) findLeftoverCandidates(ctx context.Context, otherApps []AppTarget) (candidates []rawCandidate, warnings []error, err error) {
	if c.homeDir == "" {
		return nil, nil, nil
	}
	c.setDefaults()

	libraryDir := filepath.Join(c.homeDir, "Library")
	altNames := c.bundleAltNames(ctx)
	vendor := bundleIDVendor(c.target.BundleID)
	teamID := c.bundleTeamID(ctx)

	for _, rel := range appUninstallLibraryDirs {
		if err := ctx.Err(); err != nil {
			return candidates, warnings, err
		}

		root := filepath.Join(libraryDir, rel)
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}

		shared := rel == libraryRootGroupContainers
		containerData := rel == libraryRootContainers

		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return candidates, warnings, err
			}

			path := filepath.Join(root, entry.Name())
			// The .app bundle is a candidate in its own right, contributed by
			// appBundleCandidate. Skipping it here keeps it from being listed
			// twice in the pathological case where it sits under ~/Library.
			if c.target.BundlePath != "" && path == c.target.BundlePath {
				continue
			}

			reason, ok := c.matchReasonFor(rel, stripTeamIDPrefix(rel, entry.Name(), teamID), altNames, otherApps)
			if !ok {
				// "Application Support/Google/Chrome": an app that files its
				// data under a vendor folder. Only the child named after the
				// target is offered -- never the vendor folder itself, which
				// the vendor's other products share.
				if vendor != "" && vendorNestingRoots[rel] && entry.IsDir() && strings.EqualFold(entry.Name(), vendor) {
					nested, nestedWarnings, err := c.vendorNestedCandidates(ctx, path, altNames, otherApps)
					candidates = append(candidates, nested...)
					warnings = append(warnings, nestedWarnings...)
					if err != nil {
						return candidates, warnings, err
					}
				}
				continue
			}

			candidate, warning, keep, err := c.leftoverCandidate(ctx, path, entry, reason, shared, containerData)
			if err != nil {
				return candidates, warnings, err
			}
			if warning != nil {
				warnings = append(warnings, warning)
			}
			if keep {
				candidates = append(candidates, candidate)
			}
		}
	}

	return candidates, warnings, nil
}

// vendorNestingRoots are the Library roots where applications commonly file
// their data one level down, under a vendor folder ("Application Support/
// Google/Chrome", "Caches/Google/Chrome"). Identifier-keyed roots
// (Preferences, Containers, ...) never nest this way.
var vendorNestingRoots = map[string]bool{
	"Application Support": true,
	"Caches":              true,
	"Logs":                true,
}

// vendorNestedCandidates looks inside one vendor folder for the child that is
// named after the target (by display name, one of its bundle names, or its
// exact bundle identifier). It is read-only. A vendor folder that cannot be
// listed is skipped: it holds no evidence either way.
func (c *AppUninstaller) vendorNestedCandidates(ctx context.Context, vendorDir string, altNames []string, otherApps []AppTarget) (candidates []rawCandidate, warnings []error, err error) {
	children, readErr := os.ReadDir(vendorDir)
	if readErr != nil {
		return nil, nil, nil
	}
	for _, child := range children {
		if err := ctx.Err(); err != nil {
			return candidates, warnings, err
		}
		reason, ok := c.vendorNestedMatchReason(child.Name(), altNames, otherApps)
		if !ok {
			continue
		}
		candidate, warning, keep, err := c.leftoverCandidate(ctx, filepath.Join(vendorDir, child.Name()), child, reason, false, false)
		if err != nil {
			return candidates, warnings, err
		}
		if warning != nil {
			warnings = append(warnings, warning)
		}
		if keep {
			candidates = append(candidates, candidate)
		}
	}
	return candidates, warnings, nil
}

// vendorNestedMatchReason accepts only exact evidence inside a vendor folder:
// the folder already narrows things down to one vendor, so a fuzzy name match
// there would mostly pick a sibling product ("Chrome Canary" next to
// "Chrome"). The match is scored as a known app path (Review), never Safe.
func (c *AppUninstaller) vendorNestedMatchReason(name string, altNames []string, otherApps []AppTarget) (MatchReason, bool) {
	if ownedByOtherApp(name, c.target.BundleID, c.target.Name, otherApps) {
		return MatchReason{}, false
	}
	if c.target.BundleID != "" && strings.EqualFold(name, c.target.BundleID) {
		return newMatchReason(matchSourceExactBundleID), true
	}
	if c.target.Name != "" && name == c.target.Name {
		return newMatchReason(matchSourceKnownAppPath), true
	}
	for _, alt := range altNames {
		if name == alt {
			return newMatchReason(matchSourceKnownAppPath), true
		}
	}
	return MatchReason{}, false
}

// leftoverCandidate stats and sizes one matched Library item. keep is false
// when the item was left out, in which case warning (if any) says why; err is
// only ever a context error, which aborts discovery.
func (c *AppUninstaller) leftoverCandidate(ctx context.Context, path string, entry fs.DirEntry, reason MatchReason, shared, containerData bool) (candidate rawCandidate, warning error, keep bool, err error) {
	info, infoErr := entry.Info()
	if infoErr != nil {
		return rawCandidate{}, fmt.Errorf("%s was left out: %w", path, infoErr), false, nil
	}

	isDir := info.IsDir()
	size := info.Size()
	if isDir {
		measured, sizeErr := c.pathSizeFetcher(ctx, path)
		var partial *PartialSizeError
		switch {
		case sizeErr == nil:
			size = measured
		case errors.As(sizeErr, &partial):
			size = partial.Size
			warning = fmt.Errorf(
				"%s: its size (%s) is only a lower bound, and removing it may fail unless your terminal has Full Disk Access",
				partial.Error(), utils.FormatBytes(partial.Size),
			)
		default:
			if ctxErr := ctx.Err(); ctxErr != nil {
				return rawCandidate{}, nil, false, ctxErr
			}
			return rawCandidate{}, fmt.Errorf("%s was left out: its size could not be measured: %w", path, sizeErr), false, nil
		}
	}

	reason.Detail = path
	return rawCandidate{
		entry: FileEntry{
			Path:     path,
			Size:     size,
			IsDir:    isDir,
			ModTime:  info.ModTime(),
			Category: CategoryAppUninstall,
		},
		reason:          reason,
		shared:          shared,
		isContainerData: containerData,
	}, warning, true, nil
}

// altNameRoots are the roots where a bundle name (CFBundleName and friends)
// is accepted as evidence. They hold name-keyed folders; the others are keyed
// by bundle identifier, where a bare word like "Code" proves nothing.
var altNameRoots = map[string]bool{
	"Application Support": true,
	"Caches":              true,
	"Logs":                true,
}

// genericBundleNames are CFBundleName/CFBundleExecutable values shared by many
// unrelated apps (every un-renamed Electron app is "Electron"). A folder named
// after one of them is not evidence of anything.
var genericBundleNames = map[string]bool{
	"app": true, "application": true, "electron": true, "helper": true,
	"installer": true, "java": true, "launcher": true, "main": true,
	"nwjs": true, "python": true, "run": true, "setup": true, "start": true,
	"update": true, "updater": true, "wine": true,
}

// bundleAltNames returns the names the target's Info.plist gives it besides
// its file name: "Visual Studio Code.app" calls itself "Code" and keeps its
// data in "Application Support/Code". Names equal to the file name, generic
// ones, and ones too short to mean anything are dropped. With no reader (or
// an unreadable bundle) the target is matched by its file name alone.
func (c *AppUninstaller) bundleAltNames(ctx context.Context) []string {
	if c.bundleNamesReader == nil || c.target.BundlePath == "" {
		return nil
	}
	raw := c.bundleNamesReader(ctx, filepath.Join(c.target.BundlePath, "Contents", "Info.plist"))
	seen := map[string]bool{c.target.Name: true}
	var names []string
	for _, name := range raw {
		name = strings.TrimSpace(name)
		normalized := normalizeAppName(name)
		if name == "" || seen[name] || len(normalized) < 3 || genericBundleNames[normalized] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// teamIDPrefixRoots are the Library roots where a sandboxed app files data
// under "<TeamID>.<identifier>": App Groups ("Group Containers/
// S8EX82NJP6.com.macpaw.CleanMyMac-mas") and the containers of helpers and
// login items whose own bundle identifier carries the Team ID
// ("Containers/S8EX82NJP6.com.macpaw.CleanMyMac-mas.HealthMonitor").
var teamIDPrefixRoots = map[string]bool{
	libraryRootContainers:      true,
	libraryRootGroupContainers: true,
}

// bundleTeamID returns the Team Identifier the target is signed with, or ""
// when there is no reader, no bundle, or no Team ID.
func (c *AppUninstaller) bundleTeamID(ctx context.Context) string {
	if c.teamIDReader == nil || c.target.BundlePath == "" {
		return ""
	}
	if id := c.teamIDReader(ctx, c.target.BundlePath); isTeamID(id) {
		return id
	}
	return ""
}

// stripTeamIDPrefix removes the target's own "<TeamID>." prefix from an item
// name in the roots that use it, so the identifier behind it goes through the
// usual matching. Only the exact Team ID the target is signed with is
// stripped: the identifier left over must still match the target's bundle
// ID, so the vendor's other products under the same Team ID
// ("S8EX82NJP6.com.macpaw.CleanMyMac5.CLI") stay out.
func stripTeamIDPrefix(rel, name, teamID string) string {
	if teamID == "" || !teamIDPrefixRoots[rel] {
		return name
	}
	if rest, ok := strings.CutPrefix(name, teamID+"."); ok && rest != "" {
		return rest
	}
	return name
}

// bundleIDVendor returns the vendor component of a reverse-DNS bundle
// identifier ("google" for "com.google.Chrome"), or "" when there is none.
func bundleIDVendor(bundleID string) string {
	parts := strings.Split(bundleID, ".")
	if len(parts) < 3 || parts[1] == "" || strings.EqualFold(parts[1], "apple") {
		return ""
	}
	return parts[1]
}

// matchReasonFor decides which single heuristic (strongest first) links a
// Library item to the target application.
//
// Identifier comparisons are case-insensitive: APFS is, and vendors are not
// consistent about the case they write ("com.google.Keystone.Agent.plist" next
// to "com.google.keystone.agent.plist").
//
// A shared vendor prefix alone ("com.acme.launcher" for "com.acme.editor") is
// deliberately not evidence: it is exactly how a vendor's *other* products --
// installed or not -- would be swept into an uninstall.
func (c *AppUninstaller) matchReasonFor(rel, name string, altNames []string, otherApps []AppTarget) (MatchReason, bool) {
	base := leftoverBaseName(rel, name)
	if base == "" {
		return MatchReason{}, false
	}

	bundleID := c.target.BundleID
	appName := c.target.Name

	if ownedByOtherApp(base, bundleID, appName, otherApps) {
		return MatchReason{}, false
	}

	if bundleID != "" && strings.EqualFold(base, bundleID) {
		return newMatchReason(matchSourceExactBundleID), true
	}

	if appName != "" && base == appName {
		return newMatchReason(matchSourceKnownAppPath), true
	}

	if altNameRoots[rel] {
		for _, alt := range altNames {
			if base == alt {
				return newMatchReason(matchSourceKnownAppPath), true
			}
		}
	}

	if bundleID != "" && hasBundleIDPrefix(base, bundleID) {
		return newMatchReason(matchSourceBundleIDPrefix), true
	}

	if appName != "" {
		normalized := normalizeAppName(appName)
		if normalized != "" && normalizeAppName(base) == normalized {
			return newMatchReason(matchSourceNameHeuristic), true
		}
	}

	return MatchReason{}, false
}

// hasBundleIDPrefix reports whether id extends bundleID by at least one more
// dot-separated component ("com.acme.editor.ShipIt" for "com.acme.editor").
// The trailing dot matters: "com.acme.editorpro" is a different identifier.
func hasBundleIDPrefix(id, bundleID string) bool {
	if bundleID == "" {
		return false
	}
	return strings.HasPrefix(strings.ToLower(id), strings.ToLower(bundleID)+".")
}

// ownedByOtherApp reports whether a Library item name belongs to another
// installed application rather than to the target:
//
//   - by identifier, when another app's bundle id is a longer (more specific)
//     match for it than the target's own. Uninstalling "com.acme.editor" must
//     not claim "com.acme.editor.beta.plist" while Acme Editor Beta
//     ("com.acme.editor.beta") is still installed. A tie is impossible here:
//     another installation with the target's exact id excludes every leftover
//     before discovery runs (see Scan).
//   - by name, when another installed app normalizes to the same display name
//     (CrossOver's "Steam" wrapper next to the real Steam). A directory named
//     after both proves nothing about either, so it is not offered.
func ownedByOtherApp(base, targetID, targetName string, otherApps []AppTarget) bool {
	if len(otherApps) == 0 {
		return false
	}

	targetMatch := 0
	if targetID != "" && (strings.EqualFold(base, targetID) || hasBundleIDPrefix(base, targetID)) {
		targetMatch = len(targetID)
	}
	normalizedBase := normalizeAppName(base)

	for _, app := range otherApps {
		if app.BundleID != "" && (strings.EqualFold(base, app.BundleID) || hasBundleIDPrefix(base, app.BundleID)) {
			if len(app.BundleID) > targetMatch {
				return true
			}
		}
		// Only consulted when the identifier did not already settle it for the
		// target: a name collision never takes away an identifier match.
		if targetMatch == 0 && targetName != "" && normalizedBase != "" &&
			normalizeAppName(app.Name) == normalizedBase {
			return true
		}
	}
	return false
}

// leftoverBaseName strips the suffix/prefix decorations a given Library root
// adds to the identifier it stores ("com.foo.bar.plist", "group.com.foo.bar").
func leftoverBaseName(rel, name string) string {
	switch rel {
	case "Preferences", "LaunchAgents":
		if !strings.HasSuffix(name, ".plist") {
			return ""
		}
		return strings.TrimSuffix(name, ".plist")
	case "Saved Application State":
		if !strings.HasSuffix(name, ".savedState") {
			return ""
		}
		return strings.TrimSuffix(name, ".savedState")
	case "Group Containers":
		return strings.TrimPrefix(name, "group.")
	default:
		return name
	}
}

// normalizeAppName lowercases a name and drops everything that is not a letter
// or a digit, so "Foo Bar!" and "foobar" compare equal.
func normalizeAppName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
