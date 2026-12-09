package cleaner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/viniciussouzao/tidymymac/internal/safety"
)

// PermissionFixError is a removal failure this process could not perform
// itself because it lacks the privileges the target requires, paired with
// the exact shell command a human (or a saved script) can run to finish the
// job. Today the only producer is describeRemovalError, for a .app bundle
// under /Applications owned by root -- see the RequiresSudo doc comment on
// AppUninstaller for why this cleaner reports rather than elevates.
//
// Callers that want to offer the fix (internal/commands' JSON/CLI output,
// the TUI summary screen's "save a script" option) find this with
// errors.As; anything that just wants a readable message can keep treating
// it like any other error.
type PermissionFixError struct {
	Path    string
	Command string
	Err     error
}

func (e *PermissionFixError) Error() string {
	return fmt.Sprintf(
		"removing %s requires elevated permissions -- uninstall it interactively (or with --prompt-sudo) to be asked for your administrator password, or run `%s` manually: %v",
		e.Path, e.Command, e.Err,
	)
}

func (e *PermissionFixError) Unwrap() error { return e.Err }

// PreservedError marks a selected leftover that Clean deliberately kept
// rather than failed to remove: the app's bundle could not be removed (so
// wiping its data would only reset an app that stays installed), another
// installation shares the data, or the data is shared with other apps. It is
// reported alongside the real errors so nothing disappears silently, but
// callers can tell the two apart with errors.As and present it as "kept".
//
// Command is set only when the item was kept because the bundle needs a
// PermissionFixError's elevated removal: it finishes the uninstall once that
// command has succeeded, and must never run before it (see the TUI's fix
// script, which runs bundle commands first and stops at the first failure).
type PreservedError struct {
	Path    string
	Command string
	Err     error
}

func (e *PreservedError) Error() string { return e.Err.Error() }

func (e *PreservedError) Unwrap() error { return e.Err }

// AppTarget identifies a single installed application that the user asked to
// uninstall. It is resolved before the cleaner is built (see
// DiscoverInstalledApps) and is immutable for the lifetime of an AppUninstaller.
type AppTarget struct {
	BundlePath string // /Applications/Foo.app
	BundleID   string // com.vendor.foo
	Name       string // "Foo"
}

// AppUninstaller removes an application -- its .app bundle and the leftovers it
// scattered across the user's Library. Unlike every other Cleaner, it is not
// part of DefaultRegistry(): it is built on demand for one specific target and
// registered into a throwaway registry by the caller.
//
// Known limitation: the bundle is removed with the current process's own
// privileges. A bundle in /Applications owned by root cannot be removed that
// way; the failure is reported as an error on that one entry, and the
// leftovers are then preserved rather than resetting an app that stays
// installed. See Clean, describeRemovalError and RequiresSudo.
type AppUninstaller struct {
	target          AppTarget
	homeDir         string
	bundleIDReader  func(context.Context, string) (string, error)
	pathSizeFetcher func(context.Context, string) (int64, error)
	// installedAppsFinder detects another installation using the same bundle
	// identifier. Such installations share the same Library leftovers, so
	// those leftovers must remain while either copy exists.
	installedAppsFinder func(context.Context) ([]AppTarget, error)
	// bundleNamesReader returns the names an Info.plist gives the app besides
	// its file name (CFBundleName, CFBundleDisplayName, CFBundleExecutable).
	// nil means "match by file name only"; NewAppUninstaller wires the real
	// reader, and tests leave it nil unless they exercise it.
	bundleNamesReader func(ctx context.Context, infoPlistPath string) []string
	// teamIDReader returns the Team Identifier the bundle is signed with
	// ("S8EX82NJP6"), or "" when it is unsigned, ad-hoc signed, or unreadable.
	// Sandboxed apps file their App Group and some helper containers under
	// "<TeamID>.<identifier>". nil means "no Team ID prefix is recognized";
	// NewAppUninstaller wires the real reader, and tests leave it nil unless
	// they exercise it.
	teamIDReader func(ctx context.Context, bundlePath string) string
	// bundleElevation: the caller removes a root-owned bundle through the
	// elevated helper before an executing Clean (see SetBundleElevation).
	bundleElevation bool

	// confidenceMu guards confidenceIndex. Scan publishes a whole new map while
	// a review screen may be calling ExplainCandidate concurrently, so the field
	// needs real synchronization and not just an atomic-looking assignment.
	confidenceMu sync.RWMutex
	// confidenceIndex holds the per-entry evidence scoring produced by the
	// last Scan, keyed by FileEntry.Path, and is what ExplainCandidate reads.
	// It is only ever replaced wholesale, never mutated in place after
	// publication.
	confidenceIndex map[string]Confidence

	// processChecker refuses deletion while the target app is running.
	// Defaults to the real checker; override with SetProcessChecker in tests.
	processChecker safety.ProcessChecker
}

// NewAppUninstaller builds an uninstaller for a single resolved application.
func NewAppUninstaller(target AppTarget) *AppUninstaller {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}

	return &AppUninstaller{
		target:          target,
		homeDir:         home,
		bundleIDReader:  readAppBundleID,
		pathSizeFetcher: getPathSizeBestEffort,
		installedAppsFinder: func(ctx context.Context) ([]AppTarget, error) {
			return DiscoverInstalledApps(ctx, nil, nil)
		},
		bundleNamesReader: readBundleNames,
		teamIDReader:      readTeamID,
		processChecker:    safety.NewProcessChecker(),
	}
}

// readBundleNames reads the display-related names from an Info.plist through
// plutil, which handles both XML and binary plists. A key that is missing or
// unreadable is simply not returned.
func readBundleNames(ctx context.Context, infoPlistPath string) []string {
	var names []string
	for _, key := range []string{"CFBundleName", "CFBundleDisplayName", "CFBundleExecutable"} {
		out, err := exec.CommandContext(ctx, "plutil", "-extract", key, "raw", "-o", "-", infoPlistPath).Output()
		if err != nil {
			continue
		}
		if name := strings.TrimSpace(string(out)); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// readTeamID reads the Team Identifier from the bundle's code signature
// through codesign, which prints "TeamIdentifier=<id>" on stderr. Anything
// that is not a well-formed Team ID ("not set" for Apple's own and ad-hoc
// signed apps, a codesign failure for unsigned ones) yields "".
func readTeamID(ctx context.Context, bundlePath string) string {
	// codesign exits non-zero for an unsigned bundle; its output is then
	// parsed all the same and simply holds no TeamIdentifier line.
	out, _ := exec.CommandContext(ctx, "codesign", "-dv", "--verbose=1", bundlePath).CombinedOutput()
	return parseTeamID(string(out))
}

// parseTeamID extracts a well-formed Team Identifier from codesign -dv output.
func parseTeamID(out string) string {
	for _, line := range strings.Split(out, "\n") {
		id, ok := strings.CutPrefix(strings.TrimSpace(line), "TeamIdentifier=")
		if ok && isTeamID(id) {
			return id
		}
	}
	return ""
}

// isTeamID reports whether s has the shape of an Apple Team Identifier: ten
// characters, uppercase letters and digits only.
func isTeamID(s string) bool {
	if len(s) != 10 {
		return false
	}
	for _, r := range s {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// SetProcessChecker overrides the running-process guard. It exists so callers
// and tests outside this package can inject a fake; production code should rely
// on the default wired by NewAppUninstaller.
func (c *AppUninstaller) SetProcessChecker(checker safety.ProcessChecker) {
	c.processChecker = checker
}

// Target returns the application this uninstaller was built for.
func (c *AppUninstaller) Target() AppTarget { return c.target }

func (c *AppUninstaller) Category() Category { return CategoryAppUninstall }

func (c *AppUninstaller) Name() string {
	if c.target.Name == "" {
		return "Uninstall App"
	}
	return fmt.Sprintf("Uninstall %s", c.target.Name)
}

func (c *AppUninstaller) Description() string {
	if c.target.Name == "" {
		return "Application bundle and its leftover support files"
	}
	return fmt.Sprintf("Application bundle and leftover files belonging to %s", c.target.Name)
}

// RequiresSudo is false on purpose: this cleaner never runs as root.
// Everything under ~/Library belongs to the user, and so does a bundle
// installed in ~/Applications. A bundle in /Applications owned by root is the
// one case this process cannot remove: interactive callers remove just that
// bundle through the elevated helper's narrow app-bundle job before Clean
// runs (see app_uninstaller_elevation.go); otherwise it is reported as a
// per-entry PermissionFixError rather than escalating the whole run.
func (c *AppUninstaller) RequiresSudo() bool { return false }

// targetLabel is the human-readable name used in skip reasons and errors.
func (c *AppUninstaller) targetLabel() string {
	if c.target.Name == "" {
		return "the application"
	}
	return c.target.Name
}

func (c *AppUninstaller) DeletesWholeDomain() bool { return false }

// SupportsItemSelection opts this cleaner into the review screen's per-item
// selection controls (see ItemSelectable). Every candidate -- the .app bundle
// itself and each leftover -- is individually meaningful and the set is
// always small (one application's worth), the same shape ItemSelectable was
// designed for, and DeletesWholeDomain is false so a filtered entry list is
// always honored.
func (c *AppUninstaller) SupportsItemSelection() bool { return true }

// ReconfirmGrowthThreshold implements cleaner.SizeGrowthGuard with the shared
// product threshold used by the other sensitive categories.
func (c *AppUninstaller) ReconfirmGrowthThreshold() int64 {
	return sensitiveSizeGrowthThreshold
}

// RevalidateEntrySize implements cleaner.SizeGrowthGuard, mirroring exactly the
// measurement Scan used: a directory (the .app bundle, a container, an
// Application Support folder) is re-measured recursively through the same size
// fetcher, while a plain file uses its Lstat size.
//
// This matters more here than for any other cleaner: the review screen puts an
// arbitrarily long human pause between the size preview and the confirmation,
// and the target application may still be running and actively writing into the
// very directories queued for removal. Re-measuring lets the caller notice a
// large jump and ask again instead of silently deleting much more than the user
// was shown.
//
// The fetcher field is read, never assigned, so this stays safe to call while a
// Scan is in flight (setDefaults writes those fields; a guard call must not).
func (c *AppUninstaller) RevalidateEntrySize(ctx context.Context, entry FileEntry) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	if entry.IsDir {
		fetcher := c.pathSizeFetcher
		if fetcher == nil {
			fetcher = getPathSizeBestEffort
		}
		size, err := fetcher(ctx, entry.Path)
		// A partly readable directory was offered at Scan with that same
		// partial size (and a warning saying so). Re-measuring it yields the
		// same kind of lower bound, which is exactly what this guard compares
		// against -- failing here instead would abort the whole uninstall over
		// an entry the user already chose knowing that.
		var partial *PartialSizeError
		if errors.As(err, &partial) {
			return partial.Size, nil
		}
		return size, err
	}

	info, err := os.Lstat(entry.Path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (c *AppUninstaller) setDefaults() {
	if c.bundleIDReader == nil {
		c.bundleIDReader = readAppBundleID
	}
	if c.pathSizeFetcher == nil {
		c.pathSizeFetcher = getPathSizeBestEffort
	}
	if c.installedAppsFinder == nil {
		c.installedAppsFinder = func(ctx context.Context) ([]AppTarget, error) {
			return DiscoverInstalledApps(ctx, nil, nil)
		}
	}
	if c.processChecker == nil {
		c.processChecker = safety.NewProcessChecker()
	}
}

// TargetIsRunning reports whether the target application is running right now.
// It is a side channel outside the Cleaner interface: the CLI and the TUI call
// it before the confirmation screen so the user is warned early instead of
// discovering the skip only after confirming the cleanup.
func (c *AppUninstaller) TargetIsRunning(ctx context.Context) (bool, error) {
	c.setDefaults()
	return c.processChecker.IsRunning(ctx, safety.ProcessTarget{
		BundleID:   c.target.BundleID,
		BundlePath: c.target.BundlePath,
	})
}

// Scan collects the removal candidates for the target application: its .app
// bundle plus every leftover found under ~/Library. It has no side effects:
// nothing is deleted, moved or written.
func (c *AppUninstaller) Scan(ctx context.Context, progress func(ScanProgress)) (*ScanResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	start := time.Now()
	result := &ScanResult{Category: CategoryAppUninstall}
	// A fresh index per Scan: stale scores from a previous run must never
	// outlive the entries they described. The index is built in a local map and
	// published in a single assignment at the end, so a concurrent reader
	// (ExplainCandidate from a review screen while a re-scan runs) can only ever
	// observe the complete previous index or the complete new one, never a
	// half-filled one.
	localIndex := map[string]Confidence{}
	defer func() { c.setConfidenceIndex(localIndex) }()

	c.setDefaults()

	var candidates []rawCandidate

	// The .app bundle itself, so an uninstall really uninstalls. It goes
	// through the very same scoring pipeline as the leftovers -- no special
	// case downstream.
	if bundle, ok := appBundleCandidate(ctx, c.target, c.pathSizeFetcher); ok {
		candidates = append(candidates, bundle)
	}

	if c.homeDir != "" && (c.target.BundleID != "" || c.target.Name != "") {
		otherApps, err := c.otherInstalledApps(ctx)
		switch {
		case err != nil:
			// Discovery can be incomplete (for example, a protected subtree
			// under /Applications). Keep the chosen bundle in the plan but
			// fail closed for its potentially shared leftovers.
			result.Errors = append(result.Errors, fmt.Errorf("leftovers for %s were excluded because another installation could not be ruled out: %w", c.targetLabel(), err))
		case c.sharesBundleIDWith(otherApps):
			// A user may deliberately uninstall one of two copies with the same
			// bundle ID. Its bundle is safe to remove, but its Library entries
			// belong to the remaining copy as well and must not be offered.
			result.Errors = append(result.Errors, fmt.Errorf("leftovers for %s were excluded because another installation with the same bundle identifier remains", c.targetLabel()))
		default:
			leftovers, warnings, err := c.findLeftoverCandidates(ctx, otherApps)
			result.Errors = append(result.Errors, warnings...)
			if err != nil {
				return result, err
			}
			candidates = append(candidates, leftovers...)
		}
	}

	for _, candidate := range candidates {
		// Discovery keeps the single strongest reason per candidate, so the
		// scored evidence is that one reason.
		localIndex[candidate.entry.Path] = scoreCandidate(
			[]MatchReason{candidate.reason},
			confidenceFlags{Shared: candidate.shared, ContainerData: candidate.isContainerData},
		)

		result.Entries = append(result.Entries, candidate.entry)
		result.TotalSize += candidate.entry.Size
		result.TotalFiles++
	}

	result.Duration = time.Since(start)
	if progress != nil {
		progress(ScanProgress{
			Category:   CategoryAppUninstall,
			FilesFound: result.TotalFiles,
			BytesFound: result.TotalSize,
			CurrentDir: c.target.BundlePath,
		})
	}

	return result, nil
}

// otherInstalledApps lists every installed application except the target
// itself. Discovery runs only for a fully resolved target (bundle id and bundle
// path), the only kind for which "the target" can be told apart from "another
// app"; otherwise it returns nil.
//
// It is intentionally consulted during Scan, immediately before Library
// leftovers are proposed for deletion, and again in Clean.
func (c *AppUninstaller) otherInstalledApps(ctx context.Context) ([]AppTarget, error) {
	if strings.TrimSpace(c.target.BundleID) == "" || strings.TrimSpace(c.target.BundlePath) == "" {
		return nil, nil
	}
	c.setDefaults()
	apps, err := c.installedAppsFinder(ctx)
	if err != nil {
		return nil, err
	}
	targetPath := filepath.Clean(c.target.BundlePath)
	others := make([]AppTarget, 0, len(apps))
	for _, app := range apps {
		if strings.EqualFold(filepath.Clean(app.BundlePath), targetPath) {
			continue
		}
		others = append(others, app)
	}
	return others, nil
}

// sharesBundleIDWith reports whether any of apps uses the target's bundle id.
func (c *AppUninstaller) sharesBundleIDWith(apps []AppTarget) bool {
	for _, app := range apps {
		if strings.EqualFold(app.BundleID, c.target.BundleID) {
			return true
		}
	}
	return false
}

// hasOtherInstalledCopy reports whether an installation other than target uses
// the same bundle ID.
func (c *AppUninstaller) hasOtherInstalledCopy(ctx context.Context) (bool, error) {
	others, err := c.otherInstalledApps(ctx)
	if err != nil {
		return false, err
	}
	return c.sharesBundleIDWith(others), nil
}

// Clean removes the selected entries. Errors on individual entries are
// accumulated and never abort the batch; a dry run touches nothing.
func (c *AppUninstaller) Clean(ctx context.Context, entries []FileEntry, dryRun bool, progress func(CleanProgress)) (*CleanResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	start := time.Now()
	result := &CleanResult{Category: CategoryAppUninstall, DryRun: dryRun}
	total := totalSize(entries)
	var leftoversBlocked error
	if !dryRun {
		for _, entry := range entries {
			if filepath.Clean(entry.Path) == filepath.Clean(c.target.BundlePath) {
				continue
			}
			otherCopy, err := c.hasOtherInstalledCopy(ctx)
			switch {
			case err != nil:
				leftoversBlocked = fmt.Errorf("could not rule out another installation: %w", err)
			case otherCopy:
				leftoversBlocked = fmt.Errorf("another installation with the same bundle identifier remains")
			}
			break
		}
	}

	// Deleting the files of a running app corrupts its state, so the check
	// guards every removal below. A dry run touches nothing, so it does not pay
	// the cost of shelling out to ps; callers that want to warn the user before
	// confirming use TargetIsRunning instead.
	if !dryRun {
		// "I cannot check" is not "it is safe". Without a bundle path the
		// running-process guard has nothing to match executables against and
		// would answer false for an app that is very much running, so refuse
		// the whole batch instead of deleting on the strength of a non-answer.
		// A target resolved only by bundle id (e.g. `uninstall com.acme.editor`
		// where the .app was never located) lands here.
		if strings.TrimSpace(c.target.BundlePath) == "" {
			result.Skipped = true
			result.SkipReason = fmt.Sprintf(
				"could not confirm whether %s is running: its application bundle path is unknown; nothing was removed",
				c.targetLabel(),
			)
			result.Duration = time.Since(start)
			return result, nil
		}

		running, err := c.TargetIsRunning(ctx)
		if err != nil {
			// Fail closed: a failed check is not the same as "not running".
			result.Errors = append(result.Errors, fmt.Errorf("could not verify whether %s is running: %w", c.targetLabel(), err))
			// Also surfaced as a skip so the "nothing was deleted" outcome stays
			// visible even to callers that only look at Skipped/SkipReason.
			result.Skipped = true
			result.SkipReason = fmt.Sprintf("could not verify whether %s is running; nothing was removed", c.targetLabel())
			result.Duration = time.Since(start)
			return result, nil
		}
		if running {
			result.Skipped = true
			result.SkipReason = fmt.Sprintf("%s is currently running; quit it before removing its files", c.targetLabel())
			result.Duration = time.Since(start)
			return result, nil
		}
	}

	// The bundle is reported unconditionally: it is processed out of order, so
	// the index-based throttle below could otherwise skip it, or skip the final
	// update when it happens to be the last entry.
	reportProgress := func(i int, entry FileEntry, force bool) {
		if progress != nil && (force || i%10 == 0 || i == len(entries)-1) {
			progress(CleanProgress{
				Category:     CategoryAppUninstall,
				FilesDeleted: result.FilesDeleted,
				FilesTotal:   len(entries),
				BytesDeleted: result.BytesFreed,
				BytesTotal:   total,
				CurrentFile:  entry.Path,
			})
		}
	}

	// The .app bundle goes first, and its outcome gates everything else.
	// Wiping the preferences, caches and web storage of an application that is
	// still installed does not uninstall it -- it resets it, silently throwing
	// away the user's settings and sign-ins. So when the bundle was selected
	// but cannot be removed (root-owned App Store bundle, macOS App Management
	// protection, an immutable file inside), the leftovers are preserved and
	// each one says why.
	//
	// A bundle the user deliberately deselected is a different story: cleaning
	// only the leftovers of an app that stays installed is then an explicit
	// choice, and is honored.
	bundleIdx := c.bundleEntryIndex(entries)
	var bundleBlocked error
	// bundleNeedsFix: the bundle failed with a PermissionFixError, so the
	// user is handed a command that removes it; the leftovers kept because of
	// it then get their own follow-up command to finish the uninstall.
	bundleNeedsFix := false
	if bundleIdx >= 0 {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		entry := entries[bundleIdx]
		// The preflight is read-only, so it runs in a dry run as well: the
		// preview must not promise a removal the real run will refuse.
		err := checkBundleRemovable(ctx, entry)
		// The preview mirrors what an executing run will do: when the caller
		// removes a root-owned bundle through the elevated helper first (see
		// SetBundleElevation), lacking the permission here is not a failure.
		if err != nil && dryRun && c.bundleElevation && errors.Is(err, syscall.EACCES) {
			err = nil
		}
		if err == nil && !dryRun {
			err = removeEntry(entry)
		}
		if err != nil {
			described := c.describeRemovalError(entry, err)
			var fixErr *PermissionFixError
			bundleNeedsFix = errors.As(described, &fixErr)
			result.Errors = append(result.Errors, described)
			bundleBlocked = fmt.Errorf("%s could not be removed, so its support files were kept to avoid resetting an app that is still installed", c.targetLabel())
		} else {
			result.FilesDeleted++
			result.BytesFreed += entry.Size
			reportProgress(bundleIdx, entry, true)
		}
	}

	for i, entry := range entries {
		if i == bundleIdx {
			continue
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		// Defense in depth. Shared data (a Group Container used by more than one
		// app) always scores as Caution, but that verdict is only advice: the
		// CLI and the review screen are expected to filter it out long before
		// Clean runs. This refusal makes the rule binding for any caller that
		// forgets -- deleting a shared container takes data away from an
		// application the user never asked to touch.
		//
		// Deliberate scope: only entries this uninstaller's own Scan produced
		// are second-guessed. An entry with no confidence record is not from
		// this scan (a caller-supplied path, or a call made before Scan), and
		// this cleaner has no evidence to judge it with, so it is left to the
		// caller's own vetting rather than blocked on a guess.
		//
		// This check comes before the bundle-blocked one below on purpose: the
		// follow-up command attached there removes the item without any of
		// these checks, so a shared item must never get one.
		if confidence, known := c.lookupConfidence(entry.Path); known && confidence.Shared {
			result.Errors = append(result.Errors, &PreservedError{
				Path: entry.Path,
				Err:  fmt.Errorf("refusing to remove %s: it is shared with other applications", entry.Path),
			})
			continue
		}
		if bundleBlocked != nil {
			preserved := &PreservedError{
				Path: entry.Path,
				Err:  fmt.Errorf("preserving %s: %w", entry.Path, bundleBlocked),
			}
			if bundleNeedsFix {
				preserved.Command = removeCommand(entry.Path)
			}
			result.Errors = append(result.Errors, preserved)
			continue
		}
		if leftoversBlocked != nil {
			result.Errors = append(result.Errors, &PreservedError{
				Path: entry.Path,
				Err:  fmt.Errorf("preserving %s: %w", entry.Path, leftoversBlocked),
			})
			continue
		}

		if !dryRun {
			if err := removeEntry(entry); err != nil {
				result.Errors = append(result.Errors, c.describeRemovalError(entry, err))
				continue
			}
		}

		result.FilesDeleted++
		result.BytesFreed += entry.Size
		reportProgress(i, entry, false)
	}

	result.Duration = time.Since(start)
	return result, nil
}

// bundleEntryIndex returns the index of the target's own .app bundle among
// entries, or -1 when the caller did not select it.
func (c *AppUninstaller) bundleEntryIndex(entries []FileEntry) int {
	if strings.TrimSpace(c.target.BundlePath) == "" {
		return -1
	}
	bundle := filepath.Clean(c.target.BundlePath)
	for i, entry := range entries {
		if filepath.Clean(entry.Path) == bundle {
			return i
		}
	}
	return -1
}

// removeEntry deletes one entry. An entry that is already gone counts as
// removed: the goal state is reached either way.
func removeEntry(entry FileEntry) error {
	var err error
	if entry.IsDir {
		err = os.RemoveAll(entry.Path)
	} else {
		err = os.Remove(entry.Path)
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// File flags (chflags(2)) that make an entry undeletable regardless of its
// permission bits: user/system immutable and append-only, and SIP's
// "restricted". Spelled out because package syscall does not export them.
const (
	bsdFlagUserImmutable   = 0x00000002 // UF_IMMUTABLE
	bsdFlagUserAppend      = 0x00000004 // UF_APPEND
	bsdFlagSystemImmutable = 0x00020000 // SF_IMMUTABLE
	bsdFlagSystemAppend    = 0x00040000 // SF_APPEND
	bsdFlagRestricted      = 0x00080000 // SF_RESTRICTED
	bsdFlagsUndeletable    = bsdFlagUserImmutable | bsdFlagUserAppend | bsdFlagSystemImmutable | bsdFlagSystemAppend | bsdFlagRestricted
)

// checkBundleRemovable verifies, without modifying anything, that this process
// can remove the whole bundle -- before the first file is unlinked.
//
// os.RemoveAll is not atomic and keeps going after a failure, so a bundle
// that is only *partly* removable (a user-owned .app with a root-owned helper
// inside, a single immutable file) would otherwise be left half-deleted: still
// in /Applications, no longer launchable. Unlinking an entry needs write
// permission on the directory that holds it, so it is enough to check the
// bundle's parent and every directory inside it, plus the flags of every
// entry.
//
// This cannot see macOS's App Management privacy protection (TCC), which is
// not expressed in permission bits. It does not need to: that protection
// covers the bundle as a whole, so it refuses the very first unlink and
// os.RemoveAll fails without having deleted anything.
func checkBundleRemovable(ctx context.Context, entry FileEntry) error {
	info, err := os.Lstat(entry.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := checkDeletable(filepath.Dir(entry.Path), info, true); err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}

	return filepath.WalkDir(entry.Path, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// An unreadable directory cannot be emptied either.
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == entry.Path {
			return checkDeletable(path, nil, true)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return checkDeletable(path, info, d.IsDir())
	})
}

// checkDeletable reports a permission error for path when its flags forbid
// removal (info, if given) or, for a directory, when this process may not
// remove entries from it.
func checkDeletable(path string, info fs.FileInfo, isDir bool) error {
	if info != nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Flags&bsdFlagsUndeletable != 0 {
			return &fs.PathError{Op: "remove", Path: path, Err: syscall.EPERM}
		}
	}
	if isDir {
		const wOK = 0x2 // W_OK
		if err := syscall.Access(path, wOK); err != nil {
			return &fs.PathError{Op: "remove", Path: path, Err: err}
		}
	}
	return nil
}

// describeRemovalError wraps a failed removal with context. The one case worth
// spelling out is a permission failure on the .app bundle itself: an
// application under /Applications frequently belongs to root, and this cleaner
// deliberately does not elevate (see RequiresSudo). The user gets a message
// they can act on instead of a bare EACCES. It stays an error rather than a
// Skipped result (Clean preserves the leftovers and reports each one): Skipped
// is reserved for the running-app and unverifiable-target refusals, decided
// before anything is looked at.
//
// The comparison goes through filepath.Clean, matching every other
// entry.Path/BundlePath comparison in this file (see Scan and Clean above):
// entry.Path is always the bundle path verbatim from appBundleCandidate, so
// this is defensive rather than a fix for an observed mismatch, but a raw ==
// here would be the one comparison in the file that could silently stop
// matching if that invariant ever drifted.
func (c *AppUninstaller) describeRemovalError(entry FileEntry, err error) error {
	if c.target.BundlePath != "" && filepath.Clean(entry.Path) == filepath.Clean(c.target.BundlePath) && os.IsPermission(err) {
		return &PermissionFixError{
			Path:    entry.Path,
			Command: sudoRemoveCommand(entry.Path),
			Err:     err,
		}
	}
	return err
}

// sudoRemoveCommand builds the shell command that finishes a removal this
// process could not perform itself. `rm -rf` is used even though entry.Path
// may be the bundle itself (a directory) or, in principle, a single file: -r
// is a no-op on a plain file and -f silences the "no such file" case if the
// user has already removed it by hand between runs.
func sudoRemoveCommand(path string) string {
	return "sudo " + removeCommand(path)
}

// removeCommand is the unprivileged removal of a leftover in the user's own
// Library, attached to a PreservedError once its bundle has a fix command.
func removeCommand(path string) string {
	return "rm -rf " + shellQuote(path)
}

// shellQuote wraps path in single quotes for safe use in a generated shell
// command, escaping any single quote it contains. Mirrors the escaping
// internal/scriptgen does for the same reason.
func shellQuote(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}
