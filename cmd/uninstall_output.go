package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/viniciussouzao/tidymymac/internal/cleaner"
	"github.com/viniciussouzao/tidymymac/internal/commands"
	"github.com/viniciussouzao/tidymymac/internal/elevate"
	"github.com/viniciussouzao/tidymymac/internal/tui/styles"
	"github.com/viniciussouzao/tidymymac/pkg/utils"
)

// uninstallMinConfidenceLevels are the only values --min-confidence accepts,
// weakest last. The default ("safe") is the only band a Smart Uninstall run
// removes without a human looking first -- see cleaner.Confidence.IsSafe.
var uninstallMinConfidenceLevels = []string{"safe", "review", "caution"}

func validMinConfidence(value string) bool {
	for _, v := range uninstallMinConfidenceLevels {
		if value == v {
			return true
		}
	}
	return false
}

// passesMinConfidence decides whether one entry's scored Confidence clears the
// --min-confidence bar the user asked for.
//
// This is deliberately not a `switch c.Band { ...; default: allow }`: per
// docs/ARCHITECTURE.md's Confidence section, the zero value Confidence{} (an
// entry ExplainCandidate has no evidence for) has Band == "", which is none of
// the three ConfidenceBand constants, so a permissive default would wave every
// unexplained item straight through. Callers of this function must therefore
// only ever call it with a Confidence that came back with ok == true from
// ExplainCandidate -- see filterEntriesByConfidence, the only caller. Given
// that guarantee, Band is always one of the three real constants here (never
// the zero value), and cleaner.Confidence.Meets -- shared with the TUI's
// pre-selection -- is a closed, exhaustive whitelist rather than an
// open-ended default-allow.
func passesMinConfidence(conf cleaner.Confidence, minConfidence string) bool {
	return conf.Meets(cleaner.ConfidenceBand(minConfidence))
}

// filterEntriesByConfidence keeps only the entries that both have a recorded
// Confidence (an entry with none is "unexplained", not "low confidence", and
// is dropped rather than guessed at -- see cleaner.Confidence's doc comment)
// and clear the requested --min-confidence bar.
//
// This must run on the freshly scanned entries *before* they are handed to
// commands.PrepareScanResultForClean / commands.RunCleanWithPreparedScanResult:
// those functions revalidate and tag but have no notion of confidence
// banding, so filtering after them would be too late to keep a Review/Caution
// leftover out of a "safe"-only run.
func filterEntriesByConfidence(explainer cleaner.CandidateExplainer, entries []cleaner.FileEntry, minConfidence string) []cleaner.FileEntry {
	filtered := make([]cleaner.FileEntry, 0, len(entries))
	for _, entry := range entries {
		conf, ok := explainer.ExplainCandidate(entry)
		if !ok {
			continue
		}
		if !passesMinConfidence(conf, minConfidence) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

// uninstallRunningChecker is the subset of *cleaner.AppUninstaller that
// runUninstallNonInteractive (and uninstallScanAndFilter, which it calls)
// need: the confidence explainer used to filter the preview, the target's own
// identity (for the warning message below), and TargetIsRunning -- the
// running-process side channel documented on AppUninstaller as something the
// CLI is supposed to call up front, before the confirmation/--execute step,
// rather than leaving the user to discover a refusal only after asking for
// the real deletion. Defined as an interface here, rather than depending on
// *cleaner.AppUninstaller directly, so tests in this package can inject a
// fake without reaching into internal/cleaner.
type uninstallRunningChecker interface {
	cleaner.CandidateExplainer
	Target() cleaner.AppTarget
	TargetIsRunning(ctx context.Context) (bool, error)
}

// uninstallTargetLabel is the human-readable name used in the running-app
// warning below, mirroring AppUninstaller's own (unexported) targetLabel.
func uninstallTargetLabel(target cleaner.AppTarget) string {
	if target.Name == "" {
		return "the application"
	}
	return utils.SanitizeForTerminal(target.Name)
}

// warnIfTargetRunning calls TargetIsRunning up front -- before the scan
// preview is even built -- and writes a warning to stderr if the target
// application is (or might be) running, so a dry-run reader is not surprised
// later that --execute silently refuses to remove anything (see
// CleanCategoryResult.Skipped and the exit-status check in
// runUninstallNonInteractive below).
//
// This is deliberately just an early, informational echo of the check
// AppUninstaller.Clean performs for real right before deleting: it does not
// replace that check, and does not gate whether this function runs the
// scan/clean pipeline at all. A failed check (err != nil, e.g. `ps` could not
// be consulted) is reported the same way, as a warning rather than a fatal
// error -- "I could not check" is not a reason to refuse a dry-run preview,
// and Clean will make its own (fail-closed) decision if --execute is used.
func warnIfTargetRunning(ctx context.Context, target uninstallRunningChecker) {
	label := uninstallTargetLabel(target.Target())
	running, err := target.TargetIsRunning(ctx)
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "warning: could not determine whether %s is currently running: %v\n", label, err)
	case running:
		fmt.Fprintf(os.Stderr, "warning: %s is currently running; --execute will refuse to remove its files until it is quit\n", label)
	}
}

// uninstallScanAndFilter runs a fresh scan against the throwaway registry
// built for one AppTarget, filters its entries by --min-confidence, and
// returns the result reshaped as if it were a --from-file scan restricted to
// exactly the entries approved for this run. The reshaping is what lets the
// rest of the pipeline reuse commands.PrepareScanResultForClean /
// commands.RunCleanWithPreparedScanResult unchanged, and guarantees no second
// scan ever runs between this preview and the eventual deletion.
func uninstallScanAndFilter(ctx context.Context, registry *cleaner.Registry, explainer cleaner.CandidateExplainer, minConfidence string) (commands.ScanResult, error) {
	categories := []string{string(cleaner.CategoryAppUninstall)}

	scanResult, err := commands.RunScan(ctx, registry, categories, commands.ScanOptions{Detailed: true, Config: loadedConfig}, nil)
	if err != nil {
		return commands.ScanResult{}, err
	}

	filtered := commands.ScanResult{ScannedAt: scanResult.ScannedAt, HasErrors: scanResult.HasErrors}
	for _, cat := range scanResult.Categories {
		item := cat
		if item.Err != nil {
			filtered.HasErrors = true
			filtered.Categories = append(filtered.Categories, item)
			continue
		}

		// Unlike a plain scan, an uninstall warning (leftovers excluded
		// because another installation remains, an unreadable sandbox) means
		// the uninstall may be incomplete, so it keeps failing the run.
		if len(item.Warnings) > 0 {
			filtered.HasErrors = true
		}

		item.Files = filterEntriesByConfidence(explainer, cat.Files, minConfidence)
		item.TotalFiles = len(item.Files)
		item.TotalSize = 0
		for _, f := range item.Files {
			item.TotalSize += f.Size
		}
		item.TotalSizeHuman = utils.FormatBytes(item.TotalSize)

		filtered.TotalFiles += item.TotalFiles
		filtered.TotalSize += item.TotalSize
		filtered.Categories = append(filtered.Categories, item)
	}
	filtered.TotalSizeHuman = utils.FormatBytes(filtered.TotalSize)

	return filtered, nil
}

// runUninstallNonInteractive is the --output json entry point: scan, filter
// by confidence, prepare, and (when --execute is set) clean -- entirely
// non-interactive, mirroring runCleanNonInteractive's shape in cmd/clean.go.
func runUninstallNonInteractive(ctx context.Context, registry *cleaner.Registry, target uninstallRunningChecker, minConfidence string, detailed bool, output string, promptSudo bool) error {
	warnIfTargetRunning(ctx, target)

	filtered, err := uninstallScanAndFilter(ctx, registry, target, minConfidence)
	if err != nil {
		return err
	}

	categories := []string{string(cleaner.CategoryAppUninstall)}

	prepared, err := commands.PrepareScanResultForClean(ctx, registry, filtered, categories, loadedConfig)
	if err != nil {
		return err
	}

	dryRun := !executeFlag
	elevationWarnings := elevateUninstallBundle(ctx, target, prepared, dryRun, promptSudo)

	opts := commands.CleanerOptions{
		Detailed: detailed,
		DryRun:   dryRun,
		Config:   loadedConfig,
	}

	result, err := commands.RunCleanWithPreparedScanResult(ctx, registry, prepared, categories, opts, nil)
	var scanWarnings []string
	for _, cat := range filtered.Categories {
		scanWarnings = append(scanWarnings, cat.Warnings...)
	}
	scanWarnings = append(scanWarnings, elevationWarnings...)
	if len(scanWarnings) > 0 {
		result.HasErrors = true
	}

	revalidation := &commands.RevalidationSummary{
		RevalidatedFiles: prepared.RevalidatedFiles,
		MissingFiles:     prepared.MissingFiles,
		TypeChangedFiles: prepared.TypeChangedFiles,
		EmptyCategories:  prepared.EmptyCategories,
	}

	if writeErr := commands.WriteCleanOutput(os.Stdout, commands.CleanOutput{
		ScanWarnings: scanWarnings,
		Result:       result,
		Revalidation: revalidation,
	}, output); writeErr != nil {
		return writeErr
	}

	if err != nil {
		return err
	}
	// A skip (the cleaner deliberately refusing the whole batch -- e.g. the
	// target app is running) is already visible in the JSON just written, via
	// CleanCategoryResult.Skipped/SkipReason. Without also failing here, an
	// `--execute` run that skipped everything would still exit 0 with
	// deleted_files: 0 and has_errors: false -- indistinguishable from a
	// genuine success. Only fail on it under --execute: a dry-run preview
	// never fails on its own (matching runCleanNonInteractive's convention),
	// and in practice a dry run never sets Skipped in the first place --
	// AppUninstaller.Clean's running-process check only runs when !dryRun.
	if !dryRun {
		if reason, skipped := uninstallFirstSkipReason(result); skipped {
			return fmt.Errorf("uninstall was skipped: %s", reason)
		}
	}
	if result.HasErrors {
		return fmt.Errorf("uninstall completed with errors")
	}
	return nil
}

// uninstallBundleElevator is the part of *cleaner.AppUninstaller that
// removing a root-owned bundle with elevated privileges needs. It is a
// separate, optional interface so the test doubles of uninstallRunningChecker
// keep working without it.
type uninstallBundleElevator interface {
	BundleRemovalNeedsElevation(ctx context.Context, entries []cleaner.FileEntry) (cleaner.FileEntry, bool)
	SetBundleElevation(enabled bool)
}

// elevateUninstallBundle removes a selected, root-owned bundle through the
// elevated helper's app-bundle job, before the ordinary (unprivileged) clean
// runs. That clean then finds the bundle gone and removes the leftovers; if
// the elevation was not possible or failed, the bundle is still there and
// the clean keeps the leftovers, exactly as without elevation. Only the
// bundle ever crosses the privilege boundary.
//
// Like `clean --output json`, it never prompts unless asked to: without
// --prompt-sudo, or without a terminal to prompt on, the run proceeds as
// before (the bundle is reported with its fix command) plus a warning saying
// how to let tidymymac do it. The returned warnings join the run's
// scan_warnings.
func elevateUninstallBundle(ctx context.Context, target uninstallRunningChecker, prepared commands.PreparedScanResult, dryRun, promptSudo bool) []string {
	elevator, ok := target.(uninstallBundleElevator)
	if !ok {
		return nil
	}
	var entries []cleaner.FileEntry
	for _, category := range prepared.Result.Categories {
		if category.Category == cleaner.CategoryAppUninstall {
			entries = append(entries, category.Files...)
		}
	}
	bundle, needs := elevator.BundleRemovalNeedsElevation(ctx, entries)
	if !needs {
		return nil
	}
	path := utils.SanitizeForTerminal(bundle.Path)

	canPrompt := promptSudo && controllingTerminalAvailable() && stderrIsTerminal()
	// Only a run that will really prompt may preview the bundle as removable.
	elevator.SetBundleElevation(canPrompt)
	switch {
	case !promptSudo:
		return []string{fmt.Sprintf("%s belongs to root: pass --prompt-sudo to have tidymymac remove it with your administrator password", path)}
	case !canPrompt:
		return []string{fmt.Sprintf("%s belongs to root, but no controlling terminal with terminal stderr is available to prompt for a sudo password", path)}
	case dryRun:
		return nil
	}

	fmt.Fprintf(os.Stderr, "%s belongs to root. tidymymac needs your administrator password to remove it; only this application bundle is removed with elevated privileges.\n", path)
	result, err := invokeElevated(ctx, elevate.NewAppBundlePlan(target.Target(), false))
	if removeErr := elevate.AppBundleRemoved(result, err); removeErr != nil {
		return []string{fmt.Sprintf("could not remove %s with elevated privileges: %v", path, removeErr)}
	}
	return nil
}

// uninstallFirstSkipReason returns the SkipReason of the first category the
// cleaner reported as Skipped, if any.
func uninstallFirstSkipReason(result commands.CleanResult) (string, bool) {
	for _, cat := range result.Categories {
		if cat.Skipped {
			return cat.SkipReason, true
		}
	}
	return "", false
}

// uninstallAppListEntry is the --list --output json shape for one discovered
// application.
type uninstallAppListEntry struct {
	Name       string `json:"name"`
	BundleID   string `json:"bundle_id"`
	BundlePath string `json:"bundle_path"`
}

// writeUninstallAppListJSON writes every discovered app as a JSON array.
func writeUninstallAppListJSON(w io.Writer, apps []cleaner.AppTarget) error {
	entries := make([]uninstallAppListEntry, 0, len(apps))
	for _, app := range apps {
		entries = append(entries, uninstallAppListEntry{
			Name:       app.Name,
			BundleID:   app.BundleID,
			BundlePath: app.BundlePath,
		})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(entries)
}

// writeUninstallAppListHuman writes every discovered app as a styled,
// human-readable list to w: bold name, dimmed path, one blank line between
// entries. The bundle id (needed to disambiguate two apps sharing a display
// name -- see resolveUninstallTarget) is left out of this pretty view on
// purpose; --output json still carries it for scripts.
func writeUninstallAppListHuman(w io.Writer, apps []cleaner.AppTarget) error {
	if len(apps) == 0 {
		_, err := fmt.Fprintln(w, styles.Dim.Render("no third-party applications found"))
		return err
	}

	sorted := make([]cleaner.AppTarget, len(apps))
	copy(sorted, apps)
	sort.Slice(sorted, func(i, j int) bool { return strings.ToLower(sorted[i].Name) < strings.ToLower(sorted[j].Name) })

	boldStyle := lipgloss.NewStyle().Bold(true)

	for i, app := range sorted {
		if i > 0 {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		name := utils.SanitizeForTerminal(app.Name)
		path := utils.SanitizeForTerminal(app.BundlePath)
		line := fmt.Sprintf("%s %s", boldStyle.Render(name), styles.Dim.Render("("+path+")"))
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}

// resolveUninstallTarget matches the user's positional argument (an app name
// or a bundle identifier) against the applications DiscoverInstalledApps
// found, case-insensitively. A bundle path identifies one installation. A
// bundle ID or display name may match more than one installation, in which
// case the user must provide one of the paths listed by the error.
func resolveUninstallTarget(apps []cleaner.AppTarget, query string) (cleaner.AppTarget, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return cleaner.AppTarget{}, fmt.Errorf("no application specified")
	}

	// A path is compared in its cleaned, absolute form, so what a shell
	// completes ("/Applications/Foo.app/") or a relative "./Foo.app" from
	// inside /Applications names the same bundle as the discovered path.
	pathQuery := query
	if strings.ContainsRune(query, filepath.Separator) || strings.HasSuffix(strings.ToLower(strings.TrimRight(query, "/")), ".app") {
		if abs, err := filepath.Abs(query); err == nil {
			pathQuery = abs
		}
	}
	var pathMatches []cleaner.AppTarget
	for _, app := range apps {
		if strings.EqualFold(filepath.Clean(app.BundlePath), pathQuery) {
			pathMatches = append(pathMatches, app)
		}
	}
	if len(pathMatches) == 1 {
		return pathMatches[0], nil
	}

	var bundleIDMatches []cleaner.AppTarget
	for _, app := range apps {
		if strings.EqualFold(app.BundleID, query) {
			bundleIDMatches = append(bundleIDMatches, app)
		}
	}
	if len(bundleIDMatches) == 1 {
		return bundleIDMatches[0], nil
	}
	if len(bundleIDMatches) > 1 {
		return cleaner.AppTarget{}, ambiguousUninstallTargets(query, bundleIDMatches)
	}

	var nameMatches []cleaner.AppTarget
	for _, app := range apps {
		if strings.EqualFold(app.Name, query) {
			nameMatches = append(nameMatches, app)
		}
	}

	switch len(nameMatches) {
	case 0:
		return cleaner.AppTarget{}, fmt.Errorf("no installed application matches %q; run 'tidymymac uninstall --list' to see discovered applications", query)
	case 1:
		return nameMatches[0], nil
	default:
		return cleaner.AppTarget{}, ambiguousUninstallTargets(query, nameMatches)
	}
}

// ambiguousUninstallTargets reports every matching installation. A bundle ID
// can legitimately be installed in both /Applications and ~/Applications, so
// neither a shared display name nor an identifier alone is enough to choose a
// destructive target. The displayed bundle path is accepted as a query by
// resolveUninstallTarget.
func ambiguousUninstallTargets(query string, apps []cleaner.AppTarget) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%q matches more than one installed application; specify the bundle path instead:\n", utils.SanitizeForTerminal(query))
	for _, app := range apps {
		fmt.Fprintf(&b, "  %s (%s) at %s\n", utils.SanitizeForTerminal(app.Name), utils.SanitizeForTerminal(app.BundleID), utils.SanitizeForTerminal(app.BundlePath))
	}
	return fmt.Errorf("%s", b.String())
}
